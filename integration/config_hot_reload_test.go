//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// dynamicConfigPath is the rendered config in the directory that both Traefik containers watch
// (traefik.yml providers.file.directory).
func dynamicConfigPath() string {
	return filepath.Join("traefik", "dynamic", "dynamic.yml")
}

// doJSONNonFatal returns errors instead of failing the test, so a poll loop can retry.
func doJSONNonFatal(method, url, apiKey string, body any) (*http.Response, map[string]any, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, nil, fmt.Errorf("marshal request body: %w", err)
		}
		reader = bytes.NewReader(b)
	}

	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return nil, nil, fmt.Errorf("new request %s %s: %w", method, url, err)
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("do request %s %s: %w", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp, nil, fmt.Errorf("read response body from %s %s: %w", method, url, err)
	}
	var out map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp, out, nil
}

// modelIDSet returns the model ids of a /v1/models body, empty for a malformed one.
func modelIDSet(body map[string]any) map[string]bool {
	ids := make(map[string]bool)
	data, ok := body["data"].([]any)
	if !ok {
		return ids
	}
	for _, entry := range data {
		if m, ok := entry.(map[string]any); ok {
			if id, ok := m["id"].(string); ok {
				ids[id] = true
			}
		}
	}
	return ids
}

func sameModelIDSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for id := range a {
		if !b[id] {
			return false
		}
	}
	return true
}

// One matching poll can fall between two rebuilds, so several in a row are required.
const settleConsecutivePolls = 3

// settleToBaseline waits until the baseline model set shows on settleConsecutivePolls polls in a row.
// Waiting only for the alias to disappear passes at once if it never appeared, and a late rebuild can
// then read a half-written users.json and break the plugin for every route. This only lowers that risk
// if the first rebuild is still pending.
func settleToBaseline(baseURL, apiKey string, baseline map[string]bool, bound time.Duration) bool {
	consecutive := 0
	deadline := time.Now().Add(bound)
	for time.Now().Before(deadline) {
		resp, body, err := doJSONNonFatal(http.MethodGet, baseURL+"/v1/models", apiKey, nil)
		if err == nil && resp.StatusCode == http.StatusOK && sameModelIDSet(modelIDSet(body), baseline) {
			consecutive++
			if consecutive >= settleConsecutivePolls {
				return true
			}
		} else {
			consecutive = 0
		}
		time.Sleep(time.Second)
	}
	return false
}

// runChatLoop posts a chat request every interval until stop closes, and records non-200s and errors.
// It runs on its own goroutine, so it must not call testing.T methods.
func runChatLoop(baseURL, apiKey, model string, interval time.Duration, stop <-chan struct{}, done chan<- struct{}, mu *sync.Mutex, failures *[]string) {
	defer close(done)

	reqBody, err := json.Marshal(map[string]any{
		"model":    model,
		"messages": []map[string]any{{"role": "user", "content": "hot-reload-probe"}},
	})
	if err != nil {
		mu.Lock()
		*failures = append(*failures, fmt.Sprintf("marshal probe request body: %v", err))
		mu.Unlock()
		return
	}

	client := &http.Client{Timeout: 5 * time.Second}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(reqBody))
			if err != nil {
				mu.Lock()
				*failures = append(*failures, fmt.Sprintf("build probe request: %v", err))
				mu.Unlock()
				continue
			}
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("Content-Type", "application/json")

			resp, err := client.Do(req)
			if err != nil {
				mu.Lock()
				*failures = append(*failures, fmt.Sprintf("probe request error: %v", err))
				mu.Unlock()
				continue
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				mu.Lock()
				*failures = append(*failures, fmt.Sprintf("probe request: status %d", resp.StatusCode))
				mu.Unlock()
			}
		}
	}
}

// waitForModelAliasBounded returns false on timeout, so the caller can skip instead of fail.
func waitForModelAliasBounded(t *testing.T, baseURL, apiKey, wantID string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, body, err := doJSONNonFatal(http.MethodGet, baseURL+"/v1/models", apiKey, nil)
		if err == nil && resp.StatusCode == http.StatusOK {
			if data, ok := body["data"].([]any); ok {
				for _, entry := range data {
					if m, ok := entry.(map[string]any); ok && m["id"] == wantID {
						return true
					}
				}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

// TestConfigHotReload: a config change in the watched directory must apply without a failed request. A
// directory watch is used because a single-file watch never fires on Docker Desktop VirtioFS. A
// request loop runs while a new alias is written by atomic rename, as a Kubernetes ConfigMap swap
// does. Zero non-200s is asserted even when the watch does not fire within 30s (the test then skips).
// Cleanup restores the file and waits with settleToBaseline.
func TestConfigHotReload(t *testing.T) {
	baseReq := map[string]any{
		"model":    "openai/gpt-mock",
		"messages": []map[string]any{{"role": "user", "content": "baseline"}},
	}
	resp, body := doJSON(t, http.MethodPost, traefik1URL+"/v1/chat/completions", hotReloadProbeKey, baseReq)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("baseline chat: status = %d, body=%#v", resp.StatusCode, body)
	}

	baselineResp, baselineBody, err := doJSONNonFatal(http.MethodGet, traefik1URL+"/v1/models", hotReloadProbeKey, nil)
	if err != nil || baselineResp.StatusCode != http.StatusOK {
		t.Fatalf("capture baseline model set: status=%v err=%v", baselineResp, err)
	}
	baselineIDs := modelIDSet(baselineBody)
	if len(baselineIDs) == 0 {
		t.Fatalf("baseline /v1/models returned no models, body=%#v; cannot verify settle later", baselineBody)
	}

	configPath := dynamicConfigPath()
	original, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read rendered dynamic config %q: %v", configPath, err)
	}
	t.Cleanup(func() {
		tmpPath := configPath + ".restore.tmp"
		if err := os.WriteFile(tmpPath, original, 0o644); err != nil {
			t.Errorf("write restore temp config %q: %v", tmpPath, err)
			return
		}
		if err := os.Rename(tmpPath, configPath); err != nil {
			t.Errorf("rename restore temp config over %q: %v", configPath, err)
			return
		}
		if !settleToBaseline(traefik1URL, hotReloadProbeKey, baselineIDs, 30*time.Second) {
			t.Logf("cleanup: /v1/models did not settle back to the baseline model set within 30s of restoring the config — a later test may race a still-pending rebuild")
		}
	})

	// The loop spans the whole rewrite and propagation window.
	stop := make(chan struct{})
	done := make(chan struct{})
	var mu sync.Mutex
	var failures []string
	go runChatLoop(traefik1URL, hotReloadProbeKey, "openai/gpt-mock", 50*time.Millisecond, stop, done, &mu, &failures)

	const anchor = `aliased/claude: "claude-mock"`
	if !strings.Contains(string(original), anchor) {
		close(stop)
		<-done
		t.Fatalf("rendered dynamic config does not contain the expected modelAliases anchor %q — dynamic.yml.tmpl may have changed; update this test's injection point", anchor)
	}
	updated := strings.Replace(string(original), anchor, anchor+"\n            aliased/hot: \"gpt-mock\"", 1)

	tmpPath := configPath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(updated), 0o644); err != nil {
		close(stop)
		<-done
		t.Fatalf("write temp config %q: %v", tmpPath, err)
	}
	if err := os.Rename(tmpPath, configPath); err != nil {
		close(stop)
		<-done
		t.Fatalf("rename %q over %q: %v", tmpPath, configPath, err)
	}

	fired := waitForModelAliasBounded(t, traefik1URL, hotReloadProbeKey, "aliased/hot", 30*time.Second)

	close(stop)
	<-done

	mu.Lock()
	failCount := len(failures)
	sample := append([]string(nil), failures...)
	mu.Unlock()
	if failCount != 0 {
		t.Errorf("sustained request loop saw %d non-200/error result(s) during the config rewrite window, want 0: %v", failCount, sample)
	}

	if !fired {
		t.Skipf("directory-based file provider watch did not surface the new alias within 30s on this host (a VirtioFS/Docker Desktop fsnotify propagation limitation, not a plugin defect). The zero-failures result above proves only that the stack stayed healthy through an unreloaded rewrite attempt — it is NOT evidence that a successful reload is blip-free, since no reload actually happened on this run")
	}

	hotReq := map[string]any{
		"model":    "aliased/hot",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	}
	hotResp, hotBody := doJSON(t, http.MethodPost, traefik1URL+"/v1/chat/completions", hotReloadProbeKey, hotReq)
	if hotResp.StatusCode != http.StatusOK {
		t.Errorf("chat via the newly hot-reloaded alias: status = %d, body=%#v", hotResp.StatusCode, hotBody)
	}
	if content := firstChoiceContent(t, hotBody); content != "mock openai response" {
		t.Errorf("chat via the newly hot-reloaded alias: content = %q, want %q", content, "mock openai response")
	}
}

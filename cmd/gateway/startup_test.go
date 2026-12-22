package main

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type closeCounter struct {
	http.Handler
	closes *atomic.Int32
}

func (c closeCounter) Close() error {
	c.closes.Add(1)
	return nil
}

func TestReloaderDoesNotSwapAfterCancel(t *testing.T) {
	for name, force := range map[string]bool{"poll": false, "sighup": true} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("two"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			var closes atomic.Int32
			build := func([]byte) (http.Handler, error) {
				cancel()
				return closeCounter{Handler: okHandler(), closes: &closes}, nil
			}
			sw := &swapHandler{}
			first := newGeneration(okHandler(), func() {})
			sw.cur.Store(first)
			r := newReloader(path, []byte("one"), build, sw, time.Hour, newLogger("error"))
			if !force {
				r.check(ctx, false)
			}
			r.check(ctx, force)
			if sw.cur.Load() != first {
				t.Error("a cancelled rebuild swapped the gateway")
			}
			if closes.Load() != 1 {
				t.Errorf("closes = %d, want 1 for the built gateway", closes.Load())
			}
		})
	}
}

const childConfigEnv = "LLMGW_TEST_CHILD_CONFIG"

// A SIGHUP that arrives while the first gateway is built must not end the process.
func TestSighupDuringStartupBuild(t *testing.T) {
	if cfg := os.Getenv(childConfigEnv); cfg != "" {
		os.Args = []string{"gateway", "-config", cfg, "-listen", "127.0.0.1:0", "-drain-delay", "0s", "-reload-interval", "0s"}
		if err := run(); err != nil {
			t.Fatal(err)
		}
		return
	}

	building, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(building) })
		select {
		case <-release:
		case <-r.Context().Done():
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"m"}]}`)
	}))
	defer upstream.Close()

	path := filepath.Join(t.TempDir(), "config.yaml")
	config := "providers:\n  p:\n    type: openai\n    baseUrl: " + upstream.URL + "\n    apiKey: k\n    discovery: true\n"
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSighupDuringStartupBuild$") // #nosec G204 G702 -- re-runs this test binary
	cmd.Env = append(os.Environ(), childConfigEnv+"="+path, "DO_NOT_TRACK=1")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stderr)
	select {
	case <-building:
	case <-ctx.Done():
		t.Fatal("the build never called the upstream")
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	// Give an unhandled signal time to end the child before the build finishes.
	time.Sleep(200 * time.Millisecond)
	close(release)

	reloaded := false
	for !reloaded && lines.Scan() {
		reloaded = strings.Contains(lines.Text(), "applied")
	}
	if !reloaded {
		t.Fatalf("no reload after the early SIGHUP: %v", cmd.Wait())
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, stderr)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child: %v", err)
	}
}

func TestDecodeConfigRejectsTrailingDocuments(t *testing.T) {
	cases := []struct {
		name, path, doc string
		ok              bool
	}{
		{"json", "c.json", "{}\n", true},
		{"json second value", "c.json", `{}{"providers":{}}`, false},
		{"json garbage", "c.json", `{}]`, false},
		{"yaml", "c.yaml", "---\nproviders: {}\n", true},
		{"yaml empty", "c.yaml", "", true},
		{"yaml second document", "c.yaml", "providers: {}\n---\ngroups: {}\n", false},
		{"yaml broken second document", "c.yaml", "providers: {}\n---\n{\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := decodeConfig(c.path, []byte(c.doc))
			if (err == nil) != c.ok {
				t.Errorf("err = %v, want ok=%v", err, c.ok)
			}
		})
	}
}

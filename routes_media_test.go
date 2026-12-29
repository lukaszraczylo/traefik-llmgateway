package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// modelFirst=false writes the file part before the model part.
func newMultipartTranscriptionRequest(t *testing.T, apiKey, model string, modelFirst, omitModel bool) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	writeModel := func() {
		fw, err := mw.CreateFormField("model")
		if err != nil {
			t.Fatalf("CreateFormField(model): %v", err)
		}
		if _, err := fw.Write([]byte(model)); err != nil {
			t.Fatalf("write model field: %v", err)
		}
	}
	writeFile := func() {
		fw, err := mw.CreateFormFile("file", "audio.wav")
		if err != nil {
			t.Fatalf("CreateFormFile(file): %v", err)
		}
		if _, err := fw.Write([]byte("FAKEAUDIOBYTES")); err != nil {
			t.Fatalf("write file field: %v", err)
		}
	}

	if modelFirst && !omitModel {
		writeModel()
	}
	writeFile()
	if !modelFirst && !omitModel {
		writeModel()
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, audioTranscriptionsPath, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	return req
}

// newMediaTestConfig has provider "openai" at openaiURL, group "default" and user "alice".
func newMediaTestConfig(openaiURL string, models ...string) *Config {
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"openai": {Type: "openai", BaseURL: openaiURL, APIKey: "sk-up", Models: models},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{}}}}
	return cfg
}

func newMediaTestGateway(t *testing.T, cfg *Config) *Gateway {
	t.Helper()
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw, ok := h.(*Gateway)
	if !ok {
		t.Fatal("handler is not *Gateway")
	}
	// Counter writes run synchronously, so callers can assert at once.
	gw.limiter.spawn = func(f func()) { f() }
	return gw
}

// ---- routing: the media paths are matched ahead of auth ----

// 401, not the unknown-route 404.
func TestServeHTTP_MediaRoutes_RequireAuth(t *testing.T) {
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k"}}
	gw := newMediaTestGateway(t, cfg)

	for _, path := range []string{imagesGenerationsPath, audioSpeechPath, audioTranscriptionsPath} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
			rec := httptest.NewRecorder()
			gw.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 (proves routing reached auth, not a 404 fallthrough), body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

// ---- images.generations: openai native forward ----

func TestHandleImagesGenerations_OpenAI_HappyPath_NativeForward(t *testing.T) {
	const respBody = `{"created":1734000000,"data":[{"b64_json":"xyz"}]}`
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/generations" {
			t.Errorf("upstream path = %q, want /v1/images/generations", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(respBody))
	}))
	defer srv.Close()

	gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "img-test"))

	body := map[string]any{"model": "img-test", "prompt": "a cat", "n": 1}
	req := newUnifiedRequest(t, http.MethodPost, imagesGenerationsPath, "sk-alice", body)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != respBody {
		t.Errorf("body = %q, want verbatim upstream body %q", rec.Body.String(), respBody)
	}
	if _, leaked := gotBody[gatewayAliasKey]; leaked {
		t.Errorf("upstream request body leaked %q: %v", gatewayAliasKey, gotBody)
	}
	if gotBody["model"] != "img-test" {
		t.Errorf("upstream request model = %v, want %q", gotBody["model"], "img-test")
	}

	reqCount, ok := gw.limiter.getCounter("user", "alice", metricReq, windowMin, time.Now())
	if !ok || reqCount != 1 {
		t.Errorf("user request/min counter = %d (ok=%v), want 1", reqCount, ok)
	}
	if tokIn, okIn := gw.limiter.getCounter("user", "alice", metricTokIn, windowDay, time.Now()); okIn && tokIn != 0 {
		t.Errorf("user tokin/day counter = %d, want 0 (images are never token-accounted)", tokIn)
	}
	if tokOut, okOut := gw.limiter.getCounter("user", "alice", metricTokOut, windowDay, time.Now()); okOut && tokOut != 0 {
		t.Errorf("user tokout/day counter = %d, want 0 (images are never token-accounted)", tokOut)
	}

	// resolveMediaRequest adds the total scope too.
	totalReq, ok := gw.limiter.getCounter(totalScopeKind, totalScopeID, metricReq, windowMin, time.Now())
	if !ok || totalReq != 1 {
		t.Errorf("total request/min counter = %d (ok=%v), want 1", totalReq, ok)
	}

	// One 200 records one attempt and no failure, per provider and per (provider, model).
	attempts, ok := gw.limiter.getCounter(kindProvider, "openai", metricProvAttempt, windowDay, time.Now())
	if !ok || attempts != 1 {
		t.Errorf("provider attempts/day = %d (ok=%v), want 1", attempts, ok)
	}
	fails, _ := gw.limiter.getCounter(kindProvider, "openai", metricProvFail, windowDay, time.Now())
	if fails != 0 {
		t.Errorf("provider fails/day = %d, want 0", fails)
	}
	modelAttempts, ok := gw.limiter.getCounter(kindProviderModel, "openai/img-test", metricProvAttempt, windowDay, time.Now())
	if !ok || modelAttempts != 1 {
		t.Errorf("model attempts/day = %d (ok=%v), want 1", modelAttempts, ok)
	}
}

func TestHandleImagesGenerations_ModelAlias_ResolvesToTargetUpstreamModel(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"xyz"}]}`))
	}))
	defer srv.Close()

	cfg := newMediaTestConfig(srv.URL, "img-test")
	cfg.ModelAliases = map[string]string{"aliased/image": "openai/img-test"}
	gw := newMediaTestGateway(t, cfg)

	body := map[string]any{"model": "aliased/image", "prompt": "a cat", "n": 1}
	req := newUnifiedRequest(t, http.MethodPost, imagesGenerationsPath, "sk-alice", body)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if gotBody["model"] != "img-test" {
		t.Errorf("upstream request model = %v, want the alias target's bare upstream id %q", gotBody["model"], "img-test")
	}
}

// A client's own "__alias" field must not reach the upstream: openaiAdapter.imagesGeneration deletes
// it.
func TestHandleImagesGenerations_StripsClientSuppliedAliasKey(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"created":1,"data":[]}`))
	}))
	defer srv.Close()

	gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "img-test"))

	body := map[string]any{"model": "img-test", "prompt": "a cat", gatewayAliasKey: "sneaky-client-value"}
	req := newUnifiedRequest(t, http.MethodPost, imagesGenerationsPath, "sk-alice", body)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if _, leaked := gotBody[gatewayAliasKey]; leaked {
		t.Errorf("upstream request body leaked client-supplied %q: %v", gatewayAliasKey, gotBody)
	}
}

func TestHandleImagesGenerations_MissingModel_400(t *testing.T) {
	gw := newMediaTestGateway(t, newMediaTestConfig("http://127.0.0.1:1", "img-test"))

	req := newUnifiedRequest(t, http.MethodPost, imagesGenerationsPath, "sk-alice", map[string]any{"prompt": "a cat"})
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleImagesGenerations_InvalidJSON_400(t *testing.T) {
	gw := newMediaTestGateway(t, newMediaTestConfig("http://127.0.0.1:1", "img-test"))

	req := httptest.NewRequest(http.MethodPost, imagesGenerationsPath, strings.NewReader(`{not json`))
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleImagesGenerations_RetriedOnTransientFailure(t *testing.T) {
	const respBody = `{"created":1,"data":[{"b64_json":"xyz"}]}`
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(respBody))
	}))
	defer srv.Close()

	cfg := newMediaTestConfig(srv.URL, "img-test")
	cfg.Retry = RetryConfig{Enabled: true, Attempts: 1, Backoff: "1ms"}
	gw := newMediaTestGateway(t, cfg)

	body := map[string]any{"model": "img-test", "prompt": "a cat"}
	req := newUnifiedRequest(t, http.MethodPost, imagesGenerationsPath, "sk-alice", body)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != respBody {
		t.Errorf("body = %q, want %q", rec.Body.String(), respBody)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("upstream calls = %d, want 2 (one retry)", got)
	}
}

func TestHandleImagesGenerations_Gemini_TranslatesToImagen(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"predictions":[{"bytesBase64Encoded":"b64data"}]}`))
	}))
	defer srv.Close()

	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"gemini": {Type: "gemini", BaseURL: srv.URL, APIKey: "sk-gem", Models: []string{"imagen-test"}},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice"}}}
	gw := newMediaTestGateway(t, cfg)

	body := map[string]any{"model": "imagen-test", "prompt": "a cat", "size": "1024x1024"}
	req := newUnifiedRequest(t, http.MethodPost, imagesGenerationsPath, "sk-alice", body)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1beta/models/imagen-test:predict" {
		t.Errorf("upstream path = %q, want /v1beta/models/imagen-test:predict", gotPath)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	data, _ := out["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("data = %v, want 1 entry", out["data"])
	}
	entry, _ := data[0].(map[string]any)
	if entry["b64_json"] != "b64data" {
		t.Errorf("b64_json = %v, want %q", entry["b64_json"], "b64data")
	}
}

// ---- audio.speech: openai native forward, binary streaming ----

// The fake upstream sleeps between writes: without that, chunks on loopback can coalesce into one Read
// and the test turns flaky.
func TestHandleAudioSpeech_OpenAI_StreamsBinary_WithFlushes(t *testing.T) {
	chunks := []string{"RIFF-chunk-one-", "RIFF-chunk-two-", "RIFF-chunk-three"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		fl, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("fake upstream ResponseWriter does not support Flush")
		}
		for i, c := range chunks {
			_, _ = w.Write([]byte(c))
			fl.Flush()
			if i < len(chunks)-1 {
				time.Sleep(20 * time.Millisecond)
			}
		}
	}))
	defer srv.Close()

	gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "tts-test"))

	body := map[string]any{"model": "tts-test", "input": "hello", "voice": "alloy"}
	req := newUnifiedRequest(t, http.MethodPost, audioSpeechPath, "sk-alice", body)
	rw := newRecordingWriter()
	gw.ServeHTTP(rw, req)

	if rw.status != http.StatusOK {
		t.Fatalf("status = %d, want 200", rw.status)
	}
	writes, flushes := 0, 0
	for _, e := range rw.events {
		switch e {
		case "write":
			writes++
		case "flush":
			flushes++
		}
	}
	if writes < len(chunks) {
		t.Fatalf("want >=%d writes, got %d (events=%v)", len(chunks), writes, rw.events)
	}
	if flushes < writes {
		t.Fatalf("want a flush per write (incremental delivery), got %d writes and %d flushes", writes, flushes)
	}
	if want := strings.Join(chunks, ""); rw.buf.String() != want {
		t.Errorf("body = %q, want %q", rw.buf.String(), want)
	}
	if ct := rw.hdr.Get("Content-Type"); ct != "audio/mpeg" {
		t.Errorf("Content-Type = %q, want audio/mpeg", ct)
	}
}

// audioSpeech takes []byte, so handleAudioSpeech in routes_media.go must delete "__alias" before it
// marshals.
func TestHandleAudioSpeech_StripsClientSuppliedAliasKey(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("fake-audio-bytes"))
	}))
	defer srv.Close()

	gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "tts-test"))

	body := map[string]any{"model": "tts-test", "input": "hello", gatewayAliasKey: "sneaky-client-value"}
	req := newUnifiedRequest(t, http.MethodPost, audioSpeechPath, "sk-alice", body)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if _, leaked := gotBody[gatewayAliasKey]; leaked {
		t.Errorf("upstream request body leaked client-supplied %q: %v", gatewayAliasKey, gotBody)
	}
}

func TestHandleAudioSpeech_MissingModel_400(t *testing.T) {
	gw := newMediaTestGateway(t, newMediaTestConfig("http://127.0.0.1:1", "tts-test"))

	req := newUnifiedRequest(t, http.MethodPost, audioSpeechPath, "sk-alice", map[string]any{"input": "hello"})
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
}

// ---- audio.transcriptions: openai native forward, multipart replay ----

// The "model" field follows the "file" part.
func buildMultipartTranscription(t *testing.T, model string) (body []byte, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "audio.wav")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err = fw.Write([]byte("FAKEAUDIOBYTES")); err != nil {
		t.Fatalf("write file field: %v", err)
	}
	mfw, err := mw.CreateFormField("model")
	if err != nil {
		t.Fatalf("CreateFormField(model): %v", err)
	}
	if _, err = mfw.Write([]byte(model)); err != nil {
		t.Fatalf("write model field: %v", err)
	}
	if err = mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return buf.Bytes(), mw.FormDataContentType()
}

// A bare upstream id replays the multipart bytes unchanged, without rewriteMultipartModel.
func TestHandleAudioTranscriptions_OpenAI_HappyPath_MultipartReplayed(t *testing.T) {
	const respBody = `{"text":"hello world"}`
	var gotContentType string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("upstream path = %q, want /v1/audio/transcriptions", r.URL.Path)
		}
		gotContentType = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(respBody))
	}))
	defer srv.Close()

	gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "whisper-test"))

	origBody, contentType := buildMultipartTranscription(t, "whisper-test")
	req := httptest.NewRequest(http.MethodPost, audioTranscriptionsPath, bytes.NewReader(origBody))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer sk-alice")

	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != respBody {
		t.Errorf("body = %q, want verbatim upstream body %q", rec.Body.String(), respBody)
	}
	if gotContentType != contentType {
		t.Errorf("upstream Content-Type = %q, want %q (forwarded verbatim)", gotContentType, contentType)
	}
	if !bytes.Equal(gotBody, origBody) {
		t.Errorf("upstream body was rewritten; want the exact original multipart bytes replayed unchanged")
	}
}

func TestHandleAudioTranscriptions_ModelFieldMissing_400(t *testing.T) {
	gw := newMediaTestGateway(t, newMediaTestConfig("http://127.0.0.1:1", "whisper-test"))

	req := newMultipartTranscriptionRequest(t, "sk-alice", "", true, true)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleAudioTranscriptions_InvalidContentType_400(t *testing.T) {
	gw := newMediaTestGateway(t, newMediaTestConfig("http://127.0.0.1:1", "whisper-test"))

	req := httptest.NewRequest(http.MethodPost, audioTranscriptionsPath, strings.NewReader("garbage"))
	req.Header.Set("Content-Type", "application/json") // not multipart at all
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "multipart/form-data") {
		t.Errorf("body = %q, want it to mention %q", rec.Body.String(), "multipart/form-data")
	}
}

// A multipart Content-Type that is not form-data must say so, not "model is required".
func TestHandleAudioTranscriptions_ContentTypeNotFormData_400(t *testing.T) {
	gw := newMediaTestGateway(t, newMediaTestConfig("http://127.0.0.1:1", "whisper-test"))

	req := httptest.NewRequest(http.MethodPost, audioTranscriptionsPath, strings.NewReader("--xyz--\r\n"))
	req.Header.Set("Content-Type", "multipart/mixed; boundary=xyz")
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "multipart/form-data") {
		t.Errorf("body = %q, want it to mention %q", rec.Body.String(), "multipart/form-data")
	}
}

// A truncated closing boundary is "malformed multipart body", not "model is required".
func TestHandleAudioTranscriptions_MalformedTail_400(t *testing.T) {
	gw := newMediaTestGateway(t, newMediaTestConfig("http://127.0.0.1:1", "whisper-test"))

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormField("model")
	if err != nil {
		t.Fatalf("CreateFormField(model): %v", err)
	}
	if _, err := fw.Write([]byte("whisper-test")); err != nil {
		t.Fatalf("write model field: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	contentType := mw.FormDataContentType()

	// Cut inside the closing boundary, so reading the "model" part never finds a delimiter.
	truncated := buf.Bytes()[:buf.Len()-20]

	req := httptest.NewRequest(http.MethodPost, audioTranscriptionsPath, bytes.NewReader(truncated))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "malformed multipart body") {
		t.Errorf("body = %q, want it to mention %q", rec.Body.String(), "malformed multipart body")
	}
	if strings.Contains(rec.Body.String(), "model is required") {
		t.Errorf("body = %q, must not report the misleading %q for a body that never parsed far enough to know", rec.Body.String(), "model is required")
	}
}

// Two "model" parts are refused, not resolved to the first.
func TestHandleAudioTranscriptions_DuplicateModelField_400(t *testing.T) {
	gw := newMediaTestGateway(t, newMediaTestConfig("http://127.0.0.1:1", "whisper-test"))

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, v := range []string{"whisper-test", "whisper-other"} {
		fw, err := mw.CreateFormField("model")
		if err != nil {
			t.Fatalf("CreateFormField: %v", err)
		}
		if _, err := fw.Write([]byte(v)); err != nil {
			t.Fatalf("write model field: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, audioTranscriptionsPath, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "duplicate model field") {
		t.Errorf("body = %q, want it to mention %q", rec.Body.String(), "duplicate model field")
	}
}

// A provider-prefixed id must not reach the upstream: the body is rebuilt with the bare id and the
// other parts unchanged.
func TestHandleAudioTranscriptions_PrefixedAlias_RewritesModelFieldOnly(t *testing.T) {
	const fileContent = "FAKEAUDIOBYTES-DISTINCTIVE-PAYLOAD"
	var gotContentType string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotContentType = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"text":"ok"}`))
	}))
	defer srv.Close()

	gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "whisper-test"))

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	ffw, err := mw.CreateFormFile("file", "audio.wav")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err = ffw.Write([]byte(fileContent)); err != nil {
		t.Fatalf("write file field: %v", err)
	}
	mfw, err := mw.CreateFormField("model")
	if err != nil {
		t.Fatalf("CreateFormField(model): %v", err)
	}
	// Provider-prefixed form of the same upstream model.
	if _, err = mfw.Write([]byte("openai/whisper-test")); err != nil {
		t.Fatalf("write model field: %v", err)
	}
	if err = mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, audioTranscriptionsPath, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}

	_, params, err := mime.ParseMediaType(gotContentType)
	if err != nil {
		t.Fatalf("upstream Content-Type %q did not parse: %v", gotContentType, err)
	}
	mr := multipart.NewReader(bytes.NewReader(gotBody), params["boundary"])
	var gotModel string
	var gotFile []byte
	var sawModel, sawFile bool
	for {
		part, perr := mr.NextPart()
		if perr == io.EOF { //nolint:errorlint // multipart.Reader.NextPart's own contract returns io.EOF bare
			break
		}
		if perr != nil {
			t.Fatalf("parse upstream multipart body: %v", perr)
		}
		switch part.FormName() {
		case "model":
			b, _ := io.ReadAll(part)
			gotModel = string(b)
			sawModel = true
		case "file":
			b, _ := io.ReadAll(part)
			gotFile = b
			sawFile = true
		}
		_ = part.Close()
	}

	if !sawModel || gotModel != "whisper-test" {
		t.Errorf("upstream model field = %q (present=%v), want the bare upstream id %q", gotModel, sawModel, "whisper-test")
	}
	if !sawFile || string(gotFile) != fileContent {
		t.Errorf("upstream file part = %q (present=%v), want unchanged %q", gotFile, sawFile, fileContent)
	}
}

// The alias must not reach the upstream: rewriteMultipartModel writes the target's id.
func TestHandleAudioTranscriptions_ModelAlias_RewritesModelFieldToTargetUpstreamID(t *testing.T) {
	const fileContent = "FAKEAUDIOBYTES-DISTINCTIVE-PAYLOAD"
	var gotContentType string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotContentType = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"text":"ok"}`))
	}))
	defer srv.Close()

	cfg := newMediaTestConfig(srv.URL, "whisper-test")
	cfg.ModelAliases = map[string]string{"aliased/whisper": "openai/whisper-test"}
	gw := newMediaTestGateway(t, cfg)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	ffw, err := mw.CreateFormFile("file", "audio.wav")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err = ffw.Write([]byte(fileContent)); err != nil {
		t.Fatalf("write file field: %v", err)
	}
	mfw, err := mw.CreateFormField("model")
	if err != nil {
		t.Fatalf("CreateFormField(model): %v", err)
	}
	if _, err = mfw.Write([]byte("aliased/whisper")); err != nil {
		t.Fatalf("write model field: %v", err)
	}
	if err = mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, audioTranscriptionsPath, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}

	_, params, err := mime.ParseMediaType(gotContentType)
	if err != nil {
		t.Fatalf("upstream Content-Type %q did not parse: %v", gotContentType, err)
	}
	mr := multipart.NewReader(bytes.NewReader(gotBody), params["boundary"])
	var gotModel string
	var gotFile []byte
	var sawModel, sawFile bool
	for {
		part, perr := mr.NextPart()
		if perr == io.EOF { //nolint:errorlint // multipart.Reader.NextPart's own contract returns io.EOF bare
			break
		}
		if perr != nil {
			t.Fatalf("parse upstream multipart body: %v", perr)
		}
		switch part.FormName() {
		case "model":
			b, _ := io.ReadAll(part)
			gotModel = string(b)
			sawModel = true
		case "file":
			b, _ := io.ReadAll(part)
			gotFile = b
			sawFile = true
		}
		_ = part.Close()
	}

	if !sawModel || gotModel != "whisper-test" {
		t.Errorf("upstream model field = %q (present=%v), want the alias target's bare upstream id %q", gotModel, sawModel, "whisper-test")
	}
	if !sawFile || string(gotFile) != fileContent {
		t.Errorf("upstream file part = %q (present=%v), want unchanged %q", gotFile, sawFile, fileContent)
	}
}

// A multipart body over maxRequestBytes is a 413: a truncated payload could still parse and forward
// partial audio.
func TestHandleAudioTranscriptions_OversizeBody_413(t *testing.T) {
	gw := newMediaTestGateway(t, newMediaTestConfig("http://127.0.0.1:1", "whisper-test"))

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormField("model")
	if err != nil {
		t.Fatalf("CreateFormField: %v", err)
	}
	_, _ = fw.Write([]byte("whisper-test"))
	ffw, err := mw.CreateFormFile("file", "big.wav")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_, _ = ffw.Write(bytes.Repeat([]byte("A"), maxRequestBytes+1024))
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, audioTranscriptionsPath, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413, body=%s", rec.Code, rec.Body.String())
	}
}

// ---- unit coverage for the new pure helpers ----

func TestReadCapped(t *testing.T) {
	t.Run("under limit", func(t *testing.T) {
		body, oversize, err := readCapped(strings.NewReader("hello"), 10)
		if err != nil || oversize || string(body) != "hello" {
			t.Errorf("readCapped = (%q, %v, %v), want (\"hello\", false, nil)", body, oversize, err)
		}
	})
	t.Run("exactly at limit", func(t *testing.T) {
		body, oversize, err := readCapped(strings.NewReader("0123456789"), 10)
		if err != nil || oversize || string(body) != "0123456789" {
			t.Errorf("readCapped = (%q, %v, %v), want (\"0123456789\", false, nil)", body, oversize, err)
		}
	})
	t.Run("over limit", func(t *testing.T) {
		body, oversize, err := readCapped(strings.NewReader("01234567890"), 10)
		if err != nil || !oversize || len(body) != 10 {
			t.Errorf("readCapped = (len=%d, %v, %v), want (len=10, true, nil)", len(body), oversize, err)
		}
	})
}

func TestExtractMultipartModel(t *testing.T) {
	build := func(fields []struct{ name, value string }, includeFile bool) (body []byte, boundary string) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for _, f := range fields {
			fw, err := mw.CreateFormField(f.name)
			if err != nil {
				t.Fatalf("CreateFormField: %v", err)
			}
			_, _ = fw.Write([]byte(f.value))
		}
		if includeFile {
			fw, err := mw.CreateFormFile("file", "x.wav")
			if err != nil {
				t.Fatalf("CreateFormFile: %v", err)
			}
			_, _ = fw.Write([]byte("bytes"))
		}
		if err := mw.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		return buf.Bytes(), mw.Boundary()
	}

	t.Run("model field present", func(t *testing.T) {
		body, boundary := build([]struct{ name, value string }{{"model", "whisper-1"}}, true)
		got, err := extractMultipartModel(body, boundary)
		if err != nil || got != "whisper-1" {
			t.Errorf("extractMultipartModel = (%q, %v), want (\"whisper-1\", nil)", got, err)
		}
	})
	t.Run("model field missing", func(t *testing.T) {
		body, boundary := build(nil, true)
		got, err := extractMultipartModel(body, boundary)
		if err != nil || got != "" {
			t.Errorf("extractMultipartModel = (%q, %v), want (\"\", nil)", got, err)
		}
	})
	t.Run("no parts at all", func(t *testing.T) {
		body, boundary := build(nil, false)
		got, err := extractMultipartModel(body, boundary)
		if err != nil || got != "" {
			t.Errorf("extractMultipartModel = (%q, %v), want (\"\", nil)", got, err)
		}
	})
}

// ---- gemini: audio always 501 ----

func newGeminiOnlyConfig(baseURL string, models ...string) *Config {
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"gemini": {Type: "gemini", BaseURL: baseURL, APIKey: "sk-gem", Models: models},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice"}}}
	return cfg
}

func TestHandleAudioSpeech_Gemini_Returns501(t *testing.T) {
	gw := newMediaTestGateway(t, newGeminiOnlyConfig("http://127.0.0.1:1", "gem-audio"))

	req := newUnifiedRequest(t, http.MethodPost, audioSpeechPath, "sk-alice", map[string]any{"model": "gem-audio", "input": "hi"})
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501, body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleAudioTranscriptions_Gemini_Returns501(t *testing.T) {
	gw := newMediaTestGateway(t, newGeminiOnlyConfig("http://127.0.0.1:1", "gem-audio"))

	req := newMultipartTranscriptionRequest(t, "sk-alice", "gem-audio", true, false)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501, body=%s", rec.Code, rec.Body.String())
	}
}

// ---- anthropic: all three endpoints 501, never dial upstream ----

// The BaseURL has no listener, so a 502 instead of 501 would mean that the adapter dialled.
func TestAnthropicMediaEndpoints_Return501_NeverCallUpstream(t *testing.T) {
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"anthropic": {Type: "anthropic", BaseURL: "http://127.0.0.1:1", APIKey: "sk-ant", Models: []string{"claude-media"}},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice"}}}
	gw := newMediaTestGateway(t, cfg)

	t.Run("images.generations", func(t *testing.T) {
		req := newUnifiedRequest(t, http.MethodPost, imagesGenerationsPath, "sk-alice", map[string]any{"model": "claude-media", "prompt": "a cat"})
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("status = %d, want 501, body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("audio.speech", func(t *testing.T) {
		req := newUnifiedRequest(t, http.MethodPost, audioSpeechPath, "sk-alice", map[string]any{"model": "claude-media", "input": "hi"})
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("status = %d, want 501, body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("audio.transcriptions", func(t *testing.T) {
		req := newMultipartTranscriptionRequest(t, "sk-alice", "claude-media", true, false)
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("status = %d, want 501, body=%s", rec.Code, rec.Body.String())
		}
	})
}

// ---- resolveMediaRequest failure branches, tested through images.generations ----

func TestHandleImagesGenerations_UnknownModel_404(t *testing.T) {
	gw := newMediaTestGateway(t, newMediaTestConfig("http://127.0.0.1:1", "img-test"))

	body := map[string]any{"model": "no-such-model", "prompt": "a cat"}
	req := newUnifiedRequest(t, http.MethodPost, imagesGenerationsPath, "sk-alice", body)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code, "body=%s", rec.Body.String())
}

func TestHandleImagesGenerations_LimitExceeded_429WithRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"created":1734000000,"data":[{"b64_json":"xyz"}]}`))
	}))
	defer srv.Close()

	cfg := newMediaTestConfig(srv.URL, "img-test")
	cfg.Users = &UsersConfig{Inline: []*UserConfig{
		{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{RequestsPerMinute: 1}},
	}}
	gw := newMediaTestGateway(t, cfg)

	body := map[string]any{"model": "img-test", "prompt": "a cat"}
	req1 := newUnifiedRequest(t, http.MethodPost, imagesGenerationsPath, "sk-alice", body)
	rec1 := httptest.NewRecorder()
	gw.ServeHTTP(rec1, req1)
	require.Equal(t, http.StatusOK, rec1.Code, "first request body=%s", rec1.Body.String())

	req2 := newUnifiedRequest(t, http.MethodPost, imagesGenerationsPath, "sk-alice", body)
	rec2 := httptest.NewRecorder()
	gw.ServeHTTP(rec2, req2)

	assert.Equal(t, http.StatusTooManyRequests, rec2.Code, "body=%s", rec2.Body.String())
	assert.NotEmpty(t, rec2.Header().Get("Retry-After"))
}

// ---- recordMediaModelUsage: the per-model request counter ----

// The model request counter is written on a 2xx only.
func TestHandleImagesGenerations_RecordsMediaModelUsage(t *testing.T) {
	t.Run("2xx writes the model scope's req counter", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"xyz"}]}`))
		}))
		defer srv.Close()

		gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "img-test"))
		body := map[string]any{"model": "img-test", "prompt": "a cat"}
		req := newUnifiedRequest(t, http.MethodPost, imagesGenerationsPath, "sk-alice", body)
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

		modelReq, ok := gw.limiter.getCounter(kindModel, "openai/img-test", metricReq, windowDay, time.Now())
		assert.True(t, ok)
		assert.Equal(t, int64(1), modelReq, "kindModel req counter")

		// checkAndCount already counted the user's request, so it must stay 1.
		userReq, ok := gw.limiter.getCounter("user", "alice", metricReq, windowMin, time.Now())
		assert.True(t, ok)
		assert.Equal(t, int64(1), userReq, "user scope req counter must still be exactly 1 (written once, by admission)")

		// Images have no token or cost accounting.
		if tokIn, okIn := gw.limiter.getCounter(kindModel, "openai/img-test", metricTokIn, windowDay, time.Now()); okIn && tokIn != 0 {
			t.Errorf("model scope tokin counter = %d, want 0", tokIn)
		}
		if cost, okCost := gw.limiter.getCounter(kindModel, "openai/img-test", metricCost, windowDay, time.Now()); okCost && cost != 0 {
			t.Errorf("model scope cost counter = %d, want 0", cost)
		}
	})

	t.Run("non-2xx writes no model scope counter at all", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "img-test"))
		body := map[string]any{"model": "img-test", "prompt": "a cat"}
		req := newUnifiedRequest(t, http.MethodPost, imagesGenerationsPath, "sk-alice", body)
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		require.NotEqual(t, http.StatusOK, rec.Code, "the upstream 500 must surface as a client-visible error, not 200")

		modelReq, ok := gw.limiter.getCounter(kindModel, "openai/img-test", metricReq, windowDay, time.Now())
		if ok && modelReq != 0 {
			t.Errorf("model scope req counter = %d, want 0 (a failed upstream call must write no model-scope counter)", modelReq)
		}
	})
}

// The same through openaiAdapter.audioSpeech.
func TestHandleAudioSpeech_RecordsMediaModelUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("fake-audio-bytes"))
	}))
	defer srv.Close()

	gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "tts-test"))
	body := map[string]any{"model": "tts-test", "input": "hello", "voice": "alloy"}
	req := newUnifiedRequest(t, http.MethodPost, audioSpeechPath, "sk-alice", body)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	modelReq, ok := gw.limiter.getCounter(kindModel, "openai/tts-test", metricReq, windowDay, time.Now())
	assert.True(t, ok)
	assert.Equal(t, int64(1), modelReq, "kindModel req counter")
}

// The same through openaiAdapter.audioTranscription.
func TestHandleAudioTranscriptions_RecordsMediaModelUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"text":"hello world"}`))
	}))
	defer srv.Close()

	gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "whisper-test"))
	origBody, contentType := buildMultipartTranscription(t, "whisper-test")
	req := httptest.NewRequest(http.MethodPost, audioTranscriptionsPath, bytes.NewReader(origBody))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	modelReq, ok := gw.limiter.getCounter(kindModel, "openai/whisper-test", metricReq, windowDay, time.Now())
	assert.True(t, ok)
	assert.Equal(t, int64(1), modelReq, "kindModel req counter")
}

// --- media routes' latency ---

// With admin.stats.latency on, one provider and one model latency bucket are written.
func TestHandleImagesGenerations_Latency_WrittenWhenStatsLatencyOn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"created":1,"data":[{"url":"https://example.invalid/img.png"}]}`))
	}))
	defer srv.Close()

	cfg := newMediaTestConfig(srv.URL, "img-test")
	cfg.Admin = &AdminConfig{Enabled: true, Stats: &AdminStatsConfig{Latency: true}}
	gw := newMediaTestGateway(t, cfg)

	body := map[string]any{"model": "img-test", "prompt": "a cat"}
	b, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, imagesGenerationsPath, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	now := time.Now()
	var totalProviderLat, totalModelLat int64
	for i := 0; i <= len(latencyBucketBounds); i++ {
		if v, ok := gw.limiter.getCounter(kindProvider, "openai", latencyDurationMetric(i), windowDay, now); ok {
			totalProviderLat += v
		}
		if v, ok := gw.limiter.getCounter(kindModel, "openai/img-test", latencyDurationMetric(i), windowDay, now); ok {
			totalModelLat += v
		}
	}
	assert.Equal(t, int64(1), totalProviderLat, "exactly one provider-level latency duration bucket must have been incremented")
	assert.Equal(t, int64(1), totalModelLat, "exactly one model-level latency duration bucket must have been incremented")
}

func TestHandleImagesGenerations_Latency_OffByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"created":1,"data":[{"url":"https://example.invalid/img.png"}]}`))
	}))
	defer srv.Close()

	gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "img-test"))

	body := map[string]any{"model": "img-test", "prompt": "a cat"}
	b, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, imagesGenerationsPath, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	now := time.Now()
	for i := 0; i <= len(latencyBucketBounds); i++ {
		v, ok := gw.limiter.getCounter(kindProvider, "openai", latencyDurationMetric(i), windowDay, now)
		assert.True(t, ok)
		assert.Equal(t, int64(0), v, "bucket %d must stay at 0 without admin.stats.latency", i)
	}
}

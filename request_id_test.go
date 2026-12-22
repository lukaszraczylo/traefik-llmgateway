package traefikllmgateway

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestID(t *testing.T) {
	tests := []struct {
		name, sent string
		kept       bool
	}{
		{"uuid", "0f8b4852-bbb2-85b2-85aa-441b7857cf7b", true},
		{"at the bound", strings.Repeat("a", maxRequestIDLen), true},
		{"too long", strings.Repeat("a", maxRequestIDLen+1), false},
		{"space", "a b", false},
		{"quote", `a"b`, false},
		{"line break", "a\r\nb", false},
		{"non ascii", "aé", false},
		{"empty", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.Header["X-Request-Id"] = []string{tc.sent}
			got := requestIDFor(r, "X-Request-Id")
			if (got == tc.sent) != tc.kept || !validRequestID(got) {
				t.Errorf("requestIDFor(%q) = %q, kept want %v", tc.sent, got, tc.kept)
			}
		})
	}
}

func TestRequestIDHeaderKey(t *testing.T) {
	for _, tc := range []struct{ key, header string }{{"", "X-Request-Id"}, {"X-Correlation-Id", "X-Correlation-Id"}, {"off", ""}} {
		gw, _ := newLogGateway(t, nil, func(c *Config) { c.RequestIDHeader = tc.key })
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, logRequest("GET", "/v1/models", "sk-alice-secret", ""))
		if tc.header == "" {
			if rec.Header().Get("X-Request-Id") != "" {
				t.Errorf("off: header set")
			}
		} else if rec.Header().Get(tc.header) == "" {
			t.Errorf("%q: no %s header", tc.key, tc.header)
		}
	}
}

func TestRequestIDHeaderOff_KeepsUpstreamHeader(t *testing.T) {
	gw, _ := newLogGateway(t, nil, func(c *Config) { c.RequestIDHeader = "off" })
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, logRequest("POST", "/openai/v1/chat/completions", "sk-alice-secret", `{"model":"m1"}`))
	if rec.Header().Get("X-Request-Id") != "up-123" || rec.Header().Get(upstreamIDHeader) != "" {
		t.Errorf("headers = %v", rec.Header())
	}
}

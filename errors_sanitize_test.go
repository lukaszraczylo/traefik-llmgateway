package traefikllmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

const configuredSecret = "PLACEHOLDERSECRET"

// captureLargeStderr drains the pipe while fn runs; captureStderr reads
// afterwards and would block on output above the pipe buffer.
func captureLargeStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fn()
	os.Stderr = orig
	_ = w.Close()
	return <-done
}

func TestSanitizeProviderErr_EveryContextRedacted(t *testing.T) {
	passwordURL := "http://" + "user:" + configuredSecret + "@h.invalid:1/v1"
	queryURL := "http://h.invalid:1/v1?key=" + configuredSecret
	contexts := map[string]string{
		"double quote":  `"` + configuredSecret + `"`,
		"single quote":  `'` + configuredSecret + `'`,
		"backtick":      "`" + configuredSecret + "`",
		"space":         "token " + configuredSecret + " end",
		"percent 3D":    "a%3D" + configuredSecret,
		"percent 2F":    "http%3A%2F%2F" + configuredSecret,
		"bracket":       "[" + configuredSecret + "]",
		"comma":         "a," + configuredSecret,
		"hash":          "a#" + configuredSecret,
		"line start":    configuredSecret + " failed",
		"after newline": "x\n" + configuredSecret,
	}
	for _, cfg := range []string{passwordURL, queryURL} {
		for name, msg := range contexts {
			t.Run(name, func(t *testing.T) {
				if got := sanitizeProviderErr(msg, cfg); strings.Contains(got, configuredSecret) {
					t.Errorf("credential leaked: %q", got)
				}
			})
		}
	}
}

func TestSanitizeProviderErr_ShortAndCommonComponentsKept(t *testing.T) {
	cfg := "http://h.invalid:1/v1?a=true&b=api&c=v1&d=" + configuredSecret
	const msg = "api v1 true http failed"
	if got := sanitizeProviderErr(msg, cfg); got != msg {
		t.Errorf("ordinary text redacted: %q", got)
	}
}

func TestTargetProxy_ClientQueryContributesNoComponents(t *testing.T) {
	addr := closedLoopbackAddr(t)
	h := newTargetRedirectGateway(t, "http://"+addr+"/mcp?api-key="+configuredSecret, "http://"+addr+"/a2a")
	pad := strings.Repeat("a", 950<<10)
	q := "x=127.0.0.1&y=" + url.QueryEscape("context canceled") + "&pad=" + pad
	req := httptest.NewRequest(http.MethodGet, "/mcp/alpha?"+q, nil)
	req.Header.Set("Authorization", "Bearer sk-alice")
	start := time.Now()
	out := captureLargeStderr(t, func() { h.ServeHTTP(httptest.NewRecorder(), req) })
	t.Logf("elapsed %v", time.Since(start))
	if !strings.Contains(out, "upstream connection error") {
		t.Fatalf("precondition: no connection error logged (len %d)", len(out))
	}
	if strings.Contains(out, configuredSecret) {
		t.Error("log carries the configured credential")
	}
	if !strings.Contains(out, "x=127.0.0.1") {
		t.Error("client query text was redacted")
	}
}

func TestUnparseableConfiguredURL_NoSecretInAnyErrorText(t *testing.T) {
	// Joined at run time: staticcheck rejects a constant invalid URL, and the invalid URL is the subject.
	raw := strings.Join([]string{"http://user:", configuredSecret, "/x@h"}, "")
	_, perr := url.Parse(raw)
	if perr == nil || !strings.Contains(perr.Error(), configuredSecret) {
		t.Fatalf("precondition: parse error must carry the secret: %v", perr)
	}
	t.Run("parse error", func(t *testing.T) {
		if got := sanitizeProviderErr(perr.Error(), raw); strings.Contains(got, configuredSecret) {
			t.Errorf("leaked: %q", got)
		}
	})
	t.Run("transport error", func(t *testing.T) {
		resp, err := http.Get(raw + "/v1/models") //nolint:gosec,noctx // unparseable URL, the error text is the subject
		if err == nil {
			_ = resp.Body.Close()
			t.Fatal("expected an error")
		}
		if got := sanitizeProviderErr(err.Error(), raw); strings.Contains(got, configuredSecret) {
			t.Errorf("leaked: %q", got)
		}
	})
	t.Run("overview and log", func(t *testing.T) {
		h, log := renderingsGateway(t, raw)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, adminRequest(http.MethodGet, adminOverviewPath, "sk-admin1"))
		var got adminOverviewResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Providers) != 1 {
			t.Fatalf("overview decode: %v", err)
		}
		if strings.Contains(got.Providers[0].LastErr, configuredSecret) || strings.Contains(log, configuredSecret) {
			t.Errorf("leaked: lastErr=%q log=%q", got.Providers[0].LastErr, log)
		}
	})
	t.Run("unified route", func(t *testing.T) {
		out := unifiedChatLog(t, raw, context.Background())
		if strings.Contains(out, configuredSecret) {
			t.Errorf("log leaked: %q", out)
		}
	})
}

func TestPassthrough_ClientPathAndQueryStayIntact(t *testing.T) {
	addr := closedLoopbackAddr(t)
	env := newGateEnv(t, func(c *Config) {
		c.Providers["openai"].BaseURL = "http://" + addr + "/v1?key=" + configuredSecret
	})
	req := httptest.NewRequest(http.MethodGet, "/openai/v1/x&connection&refused&dial?note=client-text", nil)
	req.Header.Set("Authorization", "Bearer sk-alice")
	out := captureStderr(t, func() { env.h.ServeHTTP(httptest.NewRecorder(), req) })
	if !strings.Contains(out, "upstream connection error") {
		t.Fatalf("precondition: no connection error logged: %q", out)
	}
	if strings.Contains(out, configuredSecret) {
		t.Errorf("log carries the configured credential: %q", out)
	}
	for _, want := range []string{"connection refused", "note=client-text"} {
		if !strings.Contains(out, want) {
			t.Errorf("client text %q was redacted: %q", want, out)
		}
	}
}

func TestSanitizeProviderErr_QueryNamesAndMinimumLength(t *testing.T) {
	t.Run("labelled query name kept", func(t *testing.T) {
		const msg = "read tcp: i/o timeout"
		if got := sanitizeProviderErr(msg, "http://h.invalid:1/v1?timeout=30"); got != msg {
			t.Errorf("label redacted: %q", got)
		}
	})
	t.Run("valueless query name redacted", func(t *testing.T) {
		if got := sanitizeProviderErr("failed ?"+configuredSecret, "http://h.invalid:1/v1?"+configuredSecret); strings.Contains(got, configuredSecret) {
			t.Errorf("leaked: %q", got)
		}
	})
	t.Run("minimum length", func(t *testing.T) {
		if got := sanitizeProviderErr("x abcd y", "http://h.invalid:1/v1?k=abcd"); got != "x *** y" {
			t.Errorf("4-character secret not redacted: %q", got)
		}
		if got := sanitizeProviderErr("x abc y", "http://h.invalid:1/v1?k=abc"); got != "x abc y" {
			t.Errorf("3-character value redacted: %q", got)
		}
	})
}

func TestConfiguredURLOf_NoGuessing(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/p?q=client", nil)
	if got := configuredURLOf(r); got != "" {
		t.Errorf("configuredURLOf without a recorded URL = %q, want empty", got)
	}
	if got := configuredURLOf(withConfiguredURL(r, "http://h.invalid/v1")); got != "http://h.invalid/v1" {
		t.Errorf("configuredURLOf = %q", got)
	}
}

const renderingMarker = "TOKEN123"

func auditPayloads(addr string) map[string]string {
	return map[string]string{
		"quote in query":       "http://" + addr + "?api-key=DUMMY\"" + renderingMarker,
		"backslash in query":   "http://" + addr + "?api-key=DUMMY\\" + renderingMarker,
		"nbsp in query":        "http://" + addr + "?api-key=DUMMY " + renderingMarker,
		"quote in password":    "http://user:DUMMY\"" + renderingMarker + "@" + addr,
		"trailing newline":     "http://user:DUMMY" + renderingMarker + "@" + addr + "\n",
		"run3 upper scheme":    "HTTP://" + renderingMarker + "@" + addr + "/v1",
		"run3 escaped userinf": "http://us%40" + renderingMarker + "@" + addr + "/v1",
		"run3 upper query":     "HTTP://" + addr + "/v1?key=" + renderingMarker,
		"plain query":          "http://" + addr + "/v1?key=" + renderingMarker,
	}
}

func TestSanitizeProviderErr_QuotedRenderings(t *testing.T) {
	addr := closedLoopbackAddr(t)
	for name, base := range auditPayloads(addr) {
		if !strings.HasPrefix(name, "quote") && !strings.HasPrefix(name, "backslash") && !strings.HasPrefix(name, "nbsp") && !strings.HasPrefix(name, "trailing") {
			continue
		}
		t.Run(name, func(t *testing.T) {
			resp, err := http.Get(base + "/v1/models") //nolint:gosec,noctx // closed loopback port, the error text is the subject
			if err == nil {
				_ = resp.Body.Close()
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), renderingMarker) {
				t.Fatalf("precondition: error does not carry the marker: %v", err)
			}
			if got := sanitizeProviderErr(err.Error(), base); strings.Contains(got, renderingMarker) || strings.Contains(got, "DUMMY") {
				t.Fatalf("credential leaked: %q", got)
			}
		})
	}
}

func TestSanitizeProviderErr_URLEncodedRendering(t *testing.T) {
	base := "http://example.invalid/v1?api-key=DUMMY\"" + renderingMarker
	for name, enc := range map[string]string{
		"query escape": url.QueryEscape(base),
		"path escape":  url.PathEscape(base),
	} {
		t.Run(name, func(t *testing.T) {
			got := sanitizeProviderErr("redirect_uri="+enc+" rejected", base)
			if strings.Contains(got, renderingMarker) || strings.Contains(got, "DUMMY") {
				t.Fatalf("credential leaked: %q", got)
			}
		})
	}
}

func withUserinfo(userinfo, path string) string {
	return "http://" + userinfo + "@h.invalid:1" + path
}

func TestSanitizeProviderErr_SecretComponentBackstop(t *testing.T) {
	cases := map[string][2]string{
		"query value":      {"http://h.invalid:1/v1?key=BACKSTOPSECRET", "http://h.invalid:1/inserted/v1?key=BACKSTOPSECRET"},
		"quoted query":     {"http://h.invalid:1/v1?key=BACK\"STOPSECRET", "http://h.invalid:1/inserted/v1?key=BACK\"STOPSECRET"},
		"password":         {withUserinfo("user:BACKSTOPSECRET", "/v1"), withUserinfo("user:BACKSTOPSECRET", "/inserted/v1")},
		"token as user":    {withUserinfo("BACKSTOPSECRET", "/v1"), withUserinfo("BACKSTOPSECRET", "/inserted/v1")},
		"escaped password": {withUserinfo("user:BACK%22STOPSECRET", "/v1"), withUserinfo("user:BACK%22STOPSECRET", "/inserted/v1")},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			msg := (&url.Error{Op: "Get", URL: c[1], Err: errors.New("refused")}).Error()
			got := sanitizeProviderErr(msg, c[0])
			if strings.Contains(got, "STOPSECRET") {
				t.Fatalf("credential leaked: %q", got)
			}
		})
	}
}

func TestSanitizeProviderErr_ShortValuesNotBlanked(t *testing.T) {
	got := sanitizeProviderErr("dial tcp: lookup v1 failed", "http://h.invalid/v1?a=v1")
	if got != "dial tcp: lookup v1 failed" {
		t.Errorf("short query value blanked an unrelated substring: %q", got)
	}
}

func renderingsGateway(t *testing.T, base string) (http.Handler, string) {
	t.Helper()
	cfg := CreateConfig()
	cfg.Admin = &AdminConfig{Enabled: true}
	cfg.Providers = map[string]*ProviderConfig{"p": {Type: "openai", BaseURL: base, APIKey: "k", Discovery: true}}
	cfg.Groups = map[string]*GroupConfig{"g": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "admin1", Group: "g", APIKey: "sk-admin1", Admin: true}}}
	var h http.Handler
	var gw *Gateway
	log := captureStderr(t, func() { h, gw = newAdminGatewayHandle(t, cfg) })
	// An armed warm-fill retry would log from its own goroutine during a later test.
	st := gw.registry.states["p"]
	st.mu.Lock()
	st.inFlight = true
	st.mu.Unlock()
	return h, log
}

func TestAdminOverview_DiscoveryErrorScrubsQuotedCredential(t *testing.T) {
	addr := closedLoopbackAddr(t)
	for name, base := range auditPayloads(addr) {
		t.Run(name, func(t *testing.T) {
			h, _ := renderingsGateway(t, base)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, adminRequest(http.MethodGet, adminOverviewPath, "sk-admin1"))
			var got adminOverviewResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Providers) != 1 {
				t.Fatalf("overview decode: %v, %s", err, rec.Body.String())
			}
			if le := got.Providers[0].LastErr; le == "" || strings.Contains(le, renderingMarker) {
				t.Errorf("lastErr = %q, want a non-empty scrubbed error", le)
			}
		})
	}
}

func TestInitialDiscoveryLog_ScrubsQuotedCredential(t *testing.T) {
	addr := closedLoopbackAddr(t)
	for name, base := range auditPayloads(addr) {
		t.Run(name, func(t *testing.T) {
			_, log := renderingsGateway(t, base)
			if !strings.Contains(log, "initial discovery") {
				t.Fatalf("precondition: no discovery failure logged: %q", log)
			}
			if strings.Contains(log, renderingMarker) {
				t.Errorf("log carries the credential: %q", log)
			}
		})
	}
}

func TestNew_CredentialBearingBaseURLStillLoads(t *testing.T) {
	addr := closedLoopbackAddr(t)
	for name, base := range auditPayloads(addr) {
		t.Run(name, func(t *testing.T) {
			cfg := CreateConfig()
			cfg.Providers = map[string]*ProviderConfig{"p": {Type: "openai", BaseURL: base, APIKey: "k"}}
			if _, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw"); err != nil {
				t.Fatalf("New must keep accepting the config: %v", err)
			}
		})
	}
}

func TestSanitizeProviderErr_Run3SpellingsStillScrubbed(t *testing.T) {
	addr := closedLoopbackAddr(t)
	for name, base := range auditPayloads(addr) {
		if !strings.HasPrefix(name, "run3") && name != "plain query" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			resp, err := http.Get(base) //nolint:gosec,noctx // closed loopback port, the error text is the subject
			if err == nil {
				_ = resp.Body.Close()
				t.Fatal("expected a dial error")
			}
			if got := sanitizeProviderErr(err.Error(), base); strings.Contains(got, renderingMarker) {
				t.Fatalf("credential leaked: %q", got)
			}
		})
	}
}

func closedLoopbackAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func TestSanitizeProviderErr_ReserialisedForms(t *testing.T) {
	const tok = "DUMMYTOKEN123"
	addr := closedLoopbackAddr(t)
	cases := []struct {
		name string
		base string
	}{
		{"upper-case scheme with userinfo", "HTTP://" + tok + "@" + addr + "/v1"},
		{"escaped userinfo, no password", "http://us%40" + tok + "@" + addr + "/v1"},
		{"upper-case scheme with query credential", "HTTP://" + addr + "/v1?key=" + tok},
		{"lower-case userinfo", "http://" + tok + "@" + addr + "/v1"},
		{"user and password", "http://user:" + tok + "@" + addr + "/v1"},
		{"lower-case query", "http://" + addr + "/v1?key=" + tok},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Get(tc.base) //nolint:gosec,noctx // loopback closed port, error text is the subject
			if err == nil {
				_ = resp.Body.Close()
				t.Fatal("expected a dial error")
			}
			if !strings.Contains(err.Error(), tok) && !strings.Contains(err.Error(), "***") {
				t.Fatalf("precondition: error text does not carry the credential: %v", err)
			}
			got := sanitizeProviderErr(err.Error(), tc.base)
			if strings.Contains(got, tok) {
				t.Fatalf("credential leaked: %q", got)
			}
		})
	}
}

func TestNew_WarnsOnceForCredentialBearingBaseURL(t *testing.T) {
	const tok = "DUMMYTOKEN123"
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"bad":  {Type: "openai", APIKey: "k", BaseURL: "https://" + tok + "@example.invalid/v1"},
		"good": {Type: "openai", APIKey: "k", BaseURL: "https://example.invalid/v1"},
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New must keep accepting the config: %v", err)
	}
	warnings, _ := h.(*Gateway).configWarningsSnapshot()
	var n int
	for _, w := range warnings {
		if strings.Contains(w, "userinfo") {
			n++
			if strings.Contains(w, tok) || !strings.Contains(w, `"bad"`) {
				t.Errorf("warning must name the provider and never the credential: %q", w)
			}
		}
	}
	if n != 1 {
		t.Errorf("userinfo warnings = %d, want 1 (%v)", n, warnings)
	}
}

func dialedErr(dialed string) string {
	return (&url.Error{Op: "Get", URL: dialed, Err: errors.New("refused")}).Error()
}

func TestSanitizeProviderErr_ResidualShapes(t *testing.T) {
	const base = "http://h.invalid:1/v1"
	const dialedBase = "http://h.invalid:1/inserted/v1"
	cases := []struct {
		name, configured, dialed, leak string
	}{
		{"empty password username", "http://LONGSECRET1:@h.invalid:1/v1", "http://LONGSECRET1:@h.invalid:1/inserted/v1", "LONGSECRET1"},
		{"lower-case percent escape", base + "?key=ABC%2FDEFGH", dialedBase + "?key=ABC%2fDEFGH", "DEFGH"},
		{"valueless query key", base + "?LONGSECRET2", dialedBase + "?LONGSECRET2", "LONGSECRET2"},
		{"semicolon separated", base + "?a=1;key=LONGSECRET3", dialedBase + "?a=1;key=LONGSECRET3", "LONGSECRET3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeProviderErr(dialedErr(tc.dialed), tc.configured)
			if strings.Contains(got, tc.leak) {
				t.Fatalf("credential leaked: %q", got)
			}
		})
	}
}

func TestSanitizeProviderErr_OverlappingSecretsDeterministic(t *testing.T) {
	configured := "http://h.invalid:1/v1?a=LONGSECRET&b=LONGSECRET-EXTRA"
	dialed := "http://h.invalid:1/inserted/v1?a=LONGSECRET&b=LONGSECRET-EXTRA"
	for i := 0; i < 50; i++ {
		got := sanitizeProviderErr(dialedErr(dialed), configured)
		if strings.Contains(got, "EXTRA") || strings.Contains(got, "LONGSECRET") {
			t.Fatalf("run %d: partial redaction left text behind: %q", i, got)
		}
	}
}

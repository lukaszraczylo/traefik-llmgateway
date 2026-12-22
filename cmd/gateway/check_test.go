package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCheckConfigContactsNothing(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			hits.Add(1)
			_ = c.Close()
		}
	}()

	path := writeFile(t, "config.yaml", `
providers:
  local:
    type: openai
    baseUrl: `+srv.URL+`/v1
    apiKey: sk-check-secret-value
    discovery: true
    discoveryInterval: 1m
    metadataPath: /model_info
redis:
  address: `+ln.Addr().String()+`
  sharedState: true
mcpServers:
  tools:
    url: `+srv.URL+`
users:
  inline:
    - {name: a, group: g, apiKey: sk-check-user-key, admin: true}
groups:
  g: {providers: []}
admin:
  enabled: true
`)
	var out bytes.Buffer
	if err := checkConfig(context.Background(), path, "gateway", &out, newLogger("error")); err != nil {
		t.Fatalf("checkConfig: %v", err)
	}
	if !strings.Contains(out.String(), "ok") || strings.Contains(out.String(), "sk-check") {
		t.Fatalf("output = %q", out.String())
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("-check made %d network contacts", n)
	}
}

func TestCheckConfigRejects(t *testing.T) {
	const secret = "sk-very-secret-value" // #nosec G101 -- test fixture
	base := "providers:\n  p:\n    type: openai\n    apiKey: " + secret + "\n"
	for name, tc := range map[string]struct{ doc, want string }{
		"unknown key":          {base + "typoKey: 1\n", "typoKey"},
		"bad discovery":        {base + "    discoveryInterval: nope\n", "discoveryInterval"},
		"construction failure": {base + "maxConcurrency: -1\n", "maxConcurrency"},
		"secret in error":      {base + "mcpServers:\n  " + secret + ": {url: \"http://x\"}\ntypo: 1\n", "typo"},
		"numeric secret":       {"providers:\n  p:\n    type: openai\n    apiKey: 98765432109\n", "apiKey"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			err := checkConfig(context.Background(), writeFile(t, "config.yaml", tc.doc), "gateway", &out, newLogger("error"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to name %q", err, tc.want)
			}
			if msg := err.Error() + out.String(); strings.Contains(msg, secret) || strings.Contains(msg, "98765432109") {
				t.Fatalf("secret printed: %s", msg)
			}
		})
	}
}

func TestRedact(t *testing.T) {
	t.Setenv("CHECK_REDACT_KEY", "from-env-value")
	doc := []byte(`{"providers":{"p":{"apiKey":"env:CHECK_REDACT_KEY"}},"redis":{"password":"literal-pass"}}`)
	got := redact(`bad from-env-value literal-pass "http://u:pw@host/x"`, doc)
	for _, s := range []string{"from-env-value", "literal-pass", "u:pw"} {
		if strings.Contains(got, s) {
			t.Fatalf("%q left in %q", s, got)
		}
	}
}

func TestParseOptionsCheck(t *testing.T) {
	o, err := parseOptions([]string{"-check"}, nil)
	if err != nil || !o.check {
		t.Fatalf("parseOptions(-check) = %+v, %v", o, err)
	}
}

func TestCheckConfigWarnsOnlyForAnUnknownProvider(t *testing.T) {
	doc := `providers:
  p:
    type: openai
    apiKey: sk-check
    discovery: true
groups:
  default: {}
modelAliases:
  al/ok: p/discovered
smartRouters:
  auto:
    tiers:
      - name: low
        models: ["p/discovered", "al/ok", "bare-model", "gone/model"]
`
	path := writeFile(t, "config.yaml", doc)
	var out bytes.Buffer
	logged := captureStderr(t, func() {
		if err := checkConfig(context.Background(), path, "gateway", &out, newLogger("error")); err != nil {
			t.Errorf("checkConfig: %v", err)
		}
	})
	if !strings.Contains(logged, `"gone/model" names no configured provider`) {
		t.Errorf("no warning for the unknown provider: %s", logged)
	}
	for _, model := range []string{"p/discovered", "al/ok", "bare-model"} {
		if strings.Contains(logged, `"`+model+`"`) {
			t.Errorf("warned for %s: %s", model, logged)
		}
	}
}

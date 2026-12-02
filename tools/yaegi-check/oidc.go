// This file probes OIDC bearer-token admission under Yaegi: discovery,
// JWKS parsing and RS256/PS256/ES256 signature checks all run in the
// interpreted plugin, against tokens this compiled harness signs.
package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"time"

	"github.com/traefik/yaegi/interp"
)

const oidcProbeModel = "gpt-oidc-probe"

type oidcProbeKeys struct {
	rsa *rsa.PrivateKey
	ec  *ecdsa.PrivateKey
}

func oidcB64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func oidcFixed(n *big.Int, size int) []byte {
	out := make([]byte, size)
	n.FillBytes(out)
	return out
}

func (k *oidcProbeKeys) jwks() ([]byte, error) {
	pub := k.ec.PublicKey
	return json.Marshal(map[string]any{"keys": []any{
		map[string]string{"kty": "RSA", "kid": "rsa", "use": "sig", "n": oidcB64(k.rsa.N.Bytes()), "e": oidcB64(big.NewInt(int64(k.rsa.E)).Bytes())},
		map[string]string{"kty": "EC", "kid": "ec", "crv": "P-256", "use": "sig", "x": oidcB64(oidcFixed(pub.X, 32)), "y": oidcB64(oidcFixed(pub.Y, 32))},
	}})
}

func (k *oidcProbeKeys) sign(alg string, claims map[string]any) (string, error) {
	kid := "rsa"
	if alg == "ES256" {
		kid = "ec"
	}
	hdr, err := json.Marshal(map[string]string{"alg": alg, "kid": kid, "typ": "JWT"})
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	input := oidcB64(hdr) + "." + oidcB64(body)
	digest := sha256.Sum256([]byte(input))
	var sig []byte
	switch alg {
	case "RS256":
		sig, err = rsa.SignPKCS1v15(rand.Reader, k.rsa, crypto.SHA256, digest[:])
	case "PS256":
		sig, err = rsa.SignPSS(rand.Reader, k.rsa, crypto.SHA256, digest[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	case "ES256":
		r, s, signErr := ecdsa.Sign(rand.Reader, k.ec, digest[:])
		err = signErr
		sig = append(oidcFixed(r, 32), oidcFixed(s, 32)...)
	default:
		return "", fmt.Errorf("oidc probe: unsupported alg %s", alg)
	}
	if err != nil {
		return "", err
	}
	return input + "." + oidcB64(sig), nil
}

func newOIDCProbeHandler(i *interp.Interpreter, pkgName, issuer, upstreamURL string) (http.Handler, error) {
	cfgVal, err := i.Eval(pkgName + ".CreateConfig()")
	if err != nil {
		return nil, fmt.Errorf("oidc probe: CreateConfig under yaegi: %w", err)
	}
	cfgJSON := `{` +
		`"providers":{"openai":{"type":"openai","baseUrl":"` + upstreamURL + `","apiKey":"sk-up","models":["` + oidcProbeModel + `"]}},` +
		`"groups":{"oidcgroup":{}},` +
		`"oidc":{"issuer":"` + issuer + `","audiences":["openwebui"],"groupClaim":"groups","groupMap":{"llm-users":"oidcgroup"}}` +
		`}`
	if err = json.Unmarshal([]byte(cfgJSON), cfgVal.Interface()); err != nil {
		return nil, fmt.Errorf("oidc probe: decode config: %w", err)
	}
	newVal, err := i.Eval(pkgName + ".New")
	if err != nil {
		return nil, fmt.Errorf("oidc probe: resolve New: %w", err)
	}
	results := newVal.Call([]reflect.Value{
		reflect.ValueOf(context.Background()),
		reflect.ValueOf(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})),
		cfgVal,
		reflect.ValueOf("llmgw-check-oidc"),
	})
	if errVal := results[1]; !errVal.IsNil() {
		return nil, fmt.Errorf("oidc probe: New returned an error: %v", errVal.Interface())
	}
	handler, ok := results[0].Interface().(http.Handler)
	if !ok || handler == nil {
		return nil, fmt.Errorf("oidc probe: New did not return an http.Handler")
	}
	return handler, nil
}

// exerciseOIDC admits RS256, PS256 and ES256 tokens, refuses a token with
// no mapped group (403) and one with the wrong audience (401).
func exerciseOIDC(i *interp.Interpreter, pkgName string) error {
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	ek, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	keys := &oidcProbeKeys{rsa: rk, ec: ek}
	jwks, err := keys.jwks()
	if err != nil {
		return err
	}
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": idp.URL, "jwks_uri": idp.URL + "/jwks"})
		case "/jwks":
			_, _ = w.Write(jwks)
		default:
			http.NotFound(w, r)
		}
	}))
	defer idp.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"` + oidcProbeModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
	}))
	defer upstream.Close()

	handler, err := newOIDCProbeHandler(i, pkgName, idp.URL, upstream.URL)
	if err != nil {
		return err
	}
	claims := func(mutate func(map[string]any)) map[string]any {
		c := map[string]any{
			"iss": idp.URL, "aud": "openwebui", "exp": time.Now().Add(time.Hour).Unix(),
			"email": "probe@x.com", "email_verified": true, "groups": []string{"llm-users"},
		}
		if mutate != nil {
			mutate(c)
		}
		return c
	}
	cases := []struct {
		mutate func(map[string]any)
		name   string
		alg    string
		want   int
	}{
		{name: "RS256", alg: "RS256", want: http.StatusOK},
		{name: "PS256", alg: "PS256", want: http.StatusOK},
		{name: "ES256", alg: "ES256", want: http.StatusOK},
		{name: "no mapped group", alg: "RS256", want: http.StatusForbidden, mutate: func(c map[string]any) { c["groups"] = []string{"other"} }},
		{name: "wrong audience", alg: "ES256", want: http.StatusUnauthorized, mutate: func(c map[string]any) { c["aud"] = "other" }},
	}
	for _, tc := range cases {
		tok, err := keys.sign(tc.alg, claims(tc.mutate))
		if err != nil {
			return err
		}
		body := `{"model":"` + oidcProbeModel + `","messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			return fmt.Errorf("oidc probe %s: status = %d, want %d, body=%s", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}
	return nil
}

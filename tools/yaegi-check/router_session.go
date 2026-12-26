// This file probes the two v2 router keys that default on, under Yaegi: session.pinIgnoresMargin and
// askTextTail. Each runs with its default and with false.
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/traefik/yaegi/interp"
)

const (
	rsKey  = "sk-rs-user" // #nosec G101 -- test fixture literal, not a real credential
	rsLong = "please design the architecture for a multi tenant billing system and compare the trade-offs of each approach in detail"
)

func rsChat(handler http.Handler, router, session string, asks ...string) *httptest.ResponseRecorder {
	var msgs []map[string]string
	for n, ask := range asks {
		if n > 0 {
			msgs = append(msgs, map[string]string{"role": "assistant", "content": "ok"})
		}
		msgs = append(msgs, map[string]string{"role": "user", "content": ask})
	}
	body, _ := json.Marshal(map[string]any{"model": router, "metadata": map[string]string{"user_id": session}, "messages": msgs}) // strings always marshal
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+rsKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func rsRouter(extra string, mins ...string) string {
	tiers := make([]string, len(mins))
	for n, m := range mins {
		tiers[n] = fmt.Sprintf(`{"name":"t%d","minScore":%s,"models":["rs/m%d"]}`, n, m, n)
	}
	return `{"classifier":"v2",` + extra + `"tiers":[` + strings.Join(tiers, ",") + `]}`
}

func rsRaw(handler http.Handler, router, messages string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+router+`","messages":`+messages+`}`))
	req.Header.Set("Authorization", "Bearer "+rsKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func exerciseRouterSessionKeys(i *interp.Interpreter, pkgName string) error {
	up := rv2Upstream(rv2GoodBody)
	defer up.Close()
	cfg := `{"providers":{"rs":{"type":"openai","baseUrl":"` + up.URL + `","apiKey":"sk-up","models":["m0","m1","m2"]}},"groups":{"g":{}},` +
		`"users":{"inline":[{"name":"rs","group":"g","apiKey":"` + rsKey + `"}]},"smartRouters":{` +
		`"rs-pin":` + rsRouter(`"session":{"enabled":true},`, "0", "300", "600") + `,` +
		`"rs-served":` + rsRouter(`"session":{"enabled":true,"pinIgnoresMargin":false},`, "0", "300", "600") + `,` +
		`"rs-tail":` + rsRouter(`"riskZ":0,"askTextCap":1024,`, "0", "500") + `,` +
		`"rs-head":` + rsRouter(`"riskZ":0,"askTextCap":1024,"askTextTail":false,`, "0", "500") + `}}`
	handler, err := newRouterV2Handler(i, pkgName, cfg)
	if err != nil {
		return err
	}

	// Only the risk margin lifts the long ask to t2, so the short follow-up keeps t2 only when the pin takes it.
	for router, want := range map[string]string{"rs-pin": "t1", "rs-served": "t2"} {
		first := rsChat(handler, router, router, rsLong)
		next := rsChat(handler, router, router, rsLong, "ok do it")
		if got, then := first.Header().Get("X-Llmgw-Router-Tier"), next.Header().Get("X-Llmgw-Router-Tier"); got != "t2" || then != want {
			return fmt.Errorf("router %q: tiers %q then %q (status %d %d, body %s), want t2 then %s", router, got, then, first.Code, next.Code, next.Body.String(), want)
		}
	}

	// A message without a role must not inherit "user" from the one before it, or this conversation takes
	// the session key, and with it the pin, of the conversation that starts with rsLong.
	rsRaw(handler, "rs-pin", `[{"role":"user","content":"`+rsLong+`"}]`)
	own := rsRaw(handler, "rs-pin", `[{"role":"user","content":""},{"content":"`+rsLong+`"},{"role":"user","content":"thanks"}]`)
	if got := own.Header().Get("X-Llmgw-Router-Tier"); got != "t0" {
		return fmt.Errorf("session key: a message without a role gave tier %q (status %d, body %s), want t0", got, own.Code, own.Body.String())
	}

	ask := strings.Repeat("The meeting moved to the second floor room. ", 80) + "\n\nProve that the recurrence has a closed form."
	for router, want := range map[string]string{"rs-tail": "t1", "rs-head": "t0"} {
		rec := rsChat(handler, router, router, ask)
		if got := rec.Header().Get("X-Llmgw-Router-Tier"); got != want {
			return fmt.Errorf("router %q: a question after a long paste went to %q (status %d), want %s", router, got, rec.Code, want)
		}
	}
	fmt.Println("yaegi-check: the session pin left out the risk margin and the ask tail was scored, and false restored both, under the interpreter")
	return nil
}

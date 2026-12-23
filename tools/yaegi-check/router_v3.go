// This file probes the v3 router model and targetTopShare under Yaegi: the decoded weights and the CRC
// buckets must give the compiled tiers, the v2 default shadow must count, and "off" must stop it.
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/traefik/yaegi/interp"
)

const (
	// rv3TopSample passes smartTopShareMinSample, after which targetTopShare sets the top threshold.
	rv3TopSample = 520
	rv3Primes    = "Prove that there are infinitely many primes of the form 4k+3 and analyse the error term."
)

// rv3ShadowCounts returns the number of shadow matrix cells and of new-ask cells of each router in the admin overview.
func rv3ShadowCounts(handler http.Handler) (map[string][2]int, error) {
	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.Header.Set("Authorization", "Bearer "+rsKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var body struct {
		Routers []struct {
			Name  string `json:"name"`
			Stats struct {
				Shadow     []json.RawMessage `json:"shadow"`
				ShadowAsks []json.RawMessage `json:"shadowAsks"`
			} `json:"stats"`
		} `json:"routers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		return nil, fmt.Errorf("GET /admin/api/overview: status=%d: %w", rec.Code, err)
	}
	out := make(map[string][2]int, len(body.Routers))
	for _, r := range body.Routers {
		out[r.Name] = [2]int{len(r.Stats.Shadow), len(r.Stats.ShadowAsks)}
	}
	return out, nil
}

func exerciseRouterV3(i *interp.Interpreter, pkgName string) error {
	up := rv2Upstream(rv2GoodBody)
	defer up.Close()
	cfg := `{"providers":{"rs":{"type":"openai","baseUrl":"` + up.URL + `","apiKey":"sk-up","models":["m0","m1","m2"]}},"groups":{"g":{}},` +
		`"users":{"inline":[{"name":"rs","group":"g","apiKey":"` + rsKey + `","admin":true}]},"admin":{"enabled":true},"metrics":{"enabled":true},"smartRouters":{` +
		`"rv3-live":` + rsRouter(`"classifier":"v3",`, "0", "300", "600") + `,` +
		`"rv3-shadowed":` + rsRouter(``, "0", "300", "600") + `,` +
		`"rv3-off":` + rsRouter(`"shadowClassifier":"off",`, "0", "300", "600") + `,` +
		`"rv3-share":` + rsRouter(`"targetTopShare":1,`, "0", "300", "600") + `}}`
	handler, err := newRouterV2Handler(i, pkgName, cfg)
	if err != nil {
		return err
	}

	// The tiers that compiled code gives these asks.
	for n, c := range []struct{ ask, tier string }{
		{"hi", "t0"}, {rsLong, "t1"}, {rv3Primes, "t2"}, {"证明这个递归有闭式解", "t2"},
	} {
		rec := rsChat(handler, "rv3-live", fmt.Sprint(n), c.ask)
		if got := rec.Header().Get("X-Llmgw-Router-Tier"); got != c.tier {
			return fmt.Errorf("router rv3-live ask %d: tier=%q status=%d, want %s", n, got, rec.Code, c.tier)
		}
	}

	rsChat(handler, "rv3-shadowed", "s", "hi")
	rsChat(handler, "rv3-off", "o", "hi")
	counts, err := rv3ShadowCounts(handler)
	if err != nil {
		return err
	}
	if counts["rv3-shadowed"] != [2]int{1, 1} || counts["rv3-off"] != [2]int{0, 0} {
		return fmt.Errorf("shadow cells = %v, want [1 1] for rv3-shadowed and [0 0] for rv3-off", counts)
	}

	for n := 0; n <= rv3TopSample; n++ {
		rec := rsChat(handler, "rv3-share", "t", rsLong)
		got := rec.Header().Get("X-Llmgw-Router-Tier")
		if (n == 0 && got != "t2") || (n == rv3TopSample && got != "t1") {
			return fmt.Errorf("router rv3-share request %d: tier=%q status=%d, want t2 first and t1 once the sample is full", n, got, rec.Code)
		}
	}
	fmt.Println("yaegi-check: the v3 model gave the compiled tiers, the default shadow counted and off stopped it, and targetTopShare raised the top threshold under the interpreter")
	return nil
}

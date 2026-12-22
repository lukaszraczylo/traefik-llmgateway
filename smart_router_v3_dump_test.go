package traefikllmgateway

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// v3TrainStrip is the tag list the training pipeline strips, as an agent deployment does.
var v3TrainStrip = []string{"system-reminder"}

// TestRouterV3DumpFeatures writes the model features of each request in ROUTER_V3_IN to ROUTER_V3_OUT, one JSON
// line each, and the v2 rank on the deployed layout to ROUTER_V3_OUT.v2. tools/router-train runs it, so training and serving share one feature extractor.
func TestRouterV3DumpFeatures(t *testing.T) {
	in, out := os.Getenv("ROUTER_V3_IN"), os.Getenv("ROUTER_V3_OUT")
	if in == "" || out == "" {
		t.Skip("ROUTER_V3_IN and ROUTER_V3_OUT are not set")
	}
	src, err := os.Open(in) // #nosec G304 G703 -- operator-set training path
	require.NoError(t, err)
	defer func() { _ = src.Close() }()
	dst, err := os.Create(out) // #nosec G304 G703 -- operator-set training path
	require.NoError(t, err)
	w := bufio.NewWriter(dst)
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	enc := json.NewEncoder(w)
	rt := evalRouter(t, evalLayouts[0].mins, smartClassifierV2)
	var ranks []byte
	for sc.Scan() {
		var row struct {
			Request map[string]any `json:"request"`
			Text    string         `json:"text"`
			Wire    string         `json:"wire"`
		}
		require.NoError(t, json.Unmarshal(sc.Bytes(), &row))
		if row.Request == nil {
			row.Request = map[string]any{"messages": []any{map[string]any{"role": "user", "content": row.Text}}}
		}
		endpoint := cacheEndpointChat
		if row.Wire == "anthropic" {
			endpoint = cacheEndpointMessages
		}
		f := extractSmartV2Strip(row.Request, endpoint, v3TrainStrip)
		require.NoError(t, enc.Encode(f.v3Features()))
		ranks = fmt.Appendf(ranks, "%d\n", classifySmart(rt, row.Request, endpoint).rank)
	}
	require.NoError(t, sc.Err())
	require.NoError(t, w.Flush())
	require.NoError(t, dst.Close())
	require.NoError(t, os.WriteFile(out+".v2", ranks, 0o600)) // #nosec G703 -- operator-set training path
}

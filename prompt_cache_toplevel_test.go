package traefikllmgateway

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A top-level cache_control already uses one of the four breakpoints the API allows.
func TestInjectCacheControlSkipsTopLevelMarker(t *testing.T) {
	req := map[string]any{
		"cache_control": map[string]any{"type": "ephemeral"},
		"system":        "s",
		"tools":         []any{map[string]any{"name": "a"}},
		"messages":      []any{map[string]any{"role": "user", "content": "u"}, map[string]any{"role": "user", "content": "v"}},
	}
	out, added := injectCacheControl(req)
	assert.Zero(t, added)
	assert.Equal(t, req, out)
}

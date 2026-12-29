package traefikllmgateway

import (
	"fmt"
	"os"
	"strings"
)

// resolveSecret resolves "env:NAME" or "file:/path" (trimmed); other values are
// literals and empty stays empty. An unset or empty target is an error. Errors
// name the variable or path, never the value.
func resolveSecret(v string) (string, error) {
	if v == "" {
		return "", nil
	}
	if name, ok := strings.CutPrefix(v, "env:"); ok {
		val := os.Getenv(name)
		if val == "" {
			return "", fmt.Errorf("llmgateway: env var %q is unset or empty", name)
		}
		return val, nil
	}
	if path, ok := strings.CutPrefix(v, "file:"); ok {
		b, err := os.ReadFile(path) // #nosec G304 -- operator-supplied file path from middleware config
		if err != nil {
			return "", fmt.Errorf("llmgateway: cannot read secret file %q: %w", path, err)
		}
		val := strings.TrimSpace(string(b))
		if val == "" {
			return "", fmt.Errorf("llmgateway: secret file %q is empty or whitespace-only", path)
		}
		return val, nil
	}
	return v, nil
}

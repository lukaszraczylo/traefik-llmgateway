// This file checks that withConfiguredURL keeps the attempt recorder reachable under Yaegi. Context keys of equal
// size match each other in the interpreter, so a lost recorder would silently stop provider accounting.
package main

import (
	"fmt"
	"strings"

	"github.com/traefik/yaegi/interp"
)

const cuProbeOK = "ok"

const cuProbeSource = `
func configuredURLKeyProbe() string {
	r, err := http.NewRequest("GET", "http://h.invalid/", nil)
	if err != nil {
		return "request: " + err.Error()
	}
	called := false
	ctx := PKG.withAttemptRecorder(r.Context(), func(resp *http.Response, err error) { called = true })
	r = PKG.withConfiguredURL(r.WithContext(ctx), "http://h.invalid/v1")
	rec := PKG.attemptRecorderFromContext(r.Context())
	if rec == nil {
		return "attempt recorder lost after withConfiguredURL"
	}
	rec(nil, nil)
	if !called {
		return "attempt recorder did not fire"
	}
	return "ok"
}`

// exerciseConfiguredURLKey wraps a request with withConfiguredURL under the interpreter and checks the attempt recorder still fires.
func exerciseConfiguredURLKey(i *interp.Interpreter, pkgName string) error {
	if _, err := i.Eval(`import "net/http"`); err != nil {
		return fmt.Errorf("configured url probe: import net/http under yaegi: %w", err)
	}
	if _, err := i.Eval(strings.ReplaceAll(cuProbeSource, "PKG", pkgName)); err != nil {
		return fmt.Errorf("configured url probe: declare the probe under yaegi: %w", err)
	}
	v, err := i.Eval("configuredURLKeyProbe()")
	if err != nil {
		return fmt.Errorf("configured url probe: run under yaegi: %w", err)
	}
	if got := v.String(); got != cuProbeOK {
		return fmt.Errorf("configured url probe: %s", got)
	}
	fmt.Println("yaegi-check: the attempt recorder survived withConfiguredURL under the interpreter")
	return nil
}

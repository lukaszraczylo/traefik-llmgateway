package main

import (
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszraczylo/oss-telemetry"
)

// captureTelemetryStderr returns what fn writes to os.Stderr.
func captureTelemetryStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	fn()
	os.Stderr = old
	_ = w.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// setOptOutEnv clears every opt-out variable, then applies set.
func setOptOutEnv(t *testing.T, set map[string]string) {
	t.Helper()
	for _, k := range telemetryOptOutVars {
		t.Setenv(k, "")
	}
	for k, v := range set {
		t.Setenv(k, v)
	}
}

func TestLogTelemetryOptOut_NonTruthyValuesAreNotReportedAsOptedOut(t *testing.T) {
	for _, v := range []string{"y", "enabled", "0", "false", "disabled", "t"} {
		t.Run(v, func(t *testing.T) {
			setOptOutEnv(t, map[string]string{"DO_NOT_TRACK": v})
			out := captureTelemetryStderr(t, func() { logTelemetryOptOut(newLogger("info")) })
			if strings.Contains(out, "opted out via") {
				t.Errorf("value %q reported as an opt-out: %s", v, out)
			}
			if !strings.Contains(out, "not a recognised opt-out value") {
				t.Errorf("value %q got no warning: %s", v, out)
			}
			if !strings.Contains(out, "not opted out") {
				t.Errorf("value %q: missing the not-opted-out line: %s", v, out)
			}
		})
	}
}

func TestLogTelemetryOptOut_SkipsNonTruthyVariableToFindTruthyOne(t *testing.T) {
	setOptOutEnv(t, map[string]string{"DO_NOT_TRACK": "0", "OSS_TELEMETRY_DISABLED": "1"})
	out := captureTelemetryStderr(t, func() { logTelemetryOptOut(newLogger("info")) })
	if !strings.Contains(out, "opted out via OSS_TELEMETRY_DISABLED=1") {
		t.Errorf("the truthy variable was not reported: %s", out)
	}
	if strings.Contains(out, "DO_NOT_TRACK=0") {
		t.Errorf("a non-truthy variable was reported: %s", out)
	}
}

func TestLogTelemetryOptOut_TruthyValues(t *testing.T) {
	for _, v := range []string{"1", "true", "yes", "on", " TRUE ", "On"} {
		t.Run(v, func(t *testing.T) {
			setOptOutEnv(t, map[string]string{"TRAEFIK_LLMGATEWAY_DISABLE_TELEMETRY": v})
			out := captureTelemetryStderr(t, func() { logTelemetryOptOut(newLogger("info")) })
			if !strings.Contains(out, "opted out via TRAEFIK_LLMGATEWAY_DISABLE_TELEMETRY=") {
				t.Errorf("value %q not reported as an opt-out: %s", v, out)
			}
		})
	}
}

func TestLogTelemetryOptOut_UnsetIsSilentAboutValues(t *testing.T) {
	setOptOutEnv(t, nil)
	out := captureTelemetryStderr(t, func() { logTelemetryOptOut(newLogger("info")) })
	if strings.Contains(out, "WARN") || strings.Contains(out, "opted out via") {
		t.Errorf("unset environment produced an opt-out or a warning: %s", out)
	}
}

type recordingTransport struct{ n atomic.Int32 }

func (r *recordingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.n.Add(1)
	return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
}

// TestTelemetryPredicateMatchesVendoredClient drives the real client over a recording transport, so no ping leaves
// the machine, and checks that the log's opt-out decision equals whether the client sent nothing.
func TestTelemetryPredicateMatchesVendoredClient(t *testing.T) {
	rt := &recordingTransport{}
	old := http.DefaultTransport
	http.DefaultTransport = rt
	t.Cleanup(func() { http.DefaultTransport = old })

	for _, v := range []string{"1", "true", "yes", "on", " Yes ", "TRUE", "0", "false", "y", "t", "enabled", "disabled", "off", "2"} {
		for _, k := range telemetryOptOutVars {
			setOptOutEnv(t, map[string]string{k: v})
			before := rt.n.Load()
			telemetry.Send("traefik-llmgateway", "1.0.0")
			telemetry.Wait(2 * time.Second)
			sent := rt.n.Load() != before
			if got := !telemetryTruthy(v); sent != got {
				t.Errorf("%s=%q: client sent=%v, predicate says it sends=%v", k, v, sent, got)
			}
		}
	}
}

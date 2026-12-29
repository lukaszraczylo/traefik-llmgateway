package traefikllmgateway

import (
	"fmt"
	"net/http"
	"os"
	"strings"
)

// logSafe escapes the line breaks in msg. A value an upstream controls, such
// as a panic or error string, must not forge extra log lines.
func logSafe(msg string) string {
	if !strings.ContainsAny(msg, "\r\n") {
		return msg
	}
	return strings.NewReplacer("\r", "\\r", "\n", "\\n").Replace(msg)
}

// logf writes an info-level log line to stderr. No timestamps — Traefik
// adds its own. Never log key material.
func (g *Gateway) logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "llmgw[%s] INFO %s\n", g.name, logSafe(fmt.Sprintf(format, args...)))
}

// warnf logs a warning to stderr, for conditions the gateway resolved itself
// with no request affected, such as a model id on two providers; errorf is for
// broken things. Never log key material. During construction the message is
// also collected for the admin overview.
func (g *Gateway) warnf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	fmt.Fprintf(os.Stderr, "llmgw[%s] WARN %s\n", g.name, logSafe(msg))
	g.noteConfigWarning(msg)
}

// configWarningsCap bounds the collected construction warnings, so the overview
// response stays bounded; configWarningsDropped counts the rest.
const configWarningsCap = 50

// noteConfigWarning collects msg only while newGateway runs; later warnings are
// on stderr only and must not grow the slice for the life of the process.
func (g *Gateway) noteConfigWarning(msg string) {
	g.warnMu.Lock()
	defer g.warnMu.Unlock()
	if !g.collectingWarnings {
		return
	}
	if len(g.configWarnings) >= configWarningsCap {
		g.configWarningsDropped++
		return
	}
	g.configWarnings = append(g.configWarnings, msg)
}

// configWarningsSnapshot returns a copy (never nil) and the dropped count.
func (g *Gateway) configWarningsSnapshot() (warnings []string, dropped int) {
	g.warnMu.Lock()
	defer g.warnMu.Unlock()
	out := make([]string, len(g.configWarnings))
	copy(out, g.configWarnings)
	return out, g.configWarningsDropped
}

// errorf writes an error-level log line to stderr. No timestamps — Traefik
// adds its own. Never log key material.
func (g *Gateway) errorf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "llmgw[%s] ERROR %s\n", g.name, logSafe(fmt.Sprintf(format, args...)))
}

// pricingWarn is the per-instance pricing warning sink, so it logs under this
// instance's llmgw[name] prefix. A package-level function would be replaced by
// the newest instance. It is a method so that it reads g.name on every call.
func (g *Gateway) pricingWarn(msg string) {
	if msg == warnCapMessage {
		g.logf("%s", msg)
		return
	}
	g.logf("pricing: no price configured for model %q; cost will be recorded as 0", msg)
	// msg is the bare unpriced model id; the cap message above is not about one
	// model, so it is not an event. No route name is known here.
	g.recordEvent(gatewayEvent{
		Model: msg, Route: routePricing, Kind: eventKindUnpriced,
		Message: fmt.Sprintf("no price configured for model %q; cost recorded as 0", msg),
	})
}

// logAuthEvent logs one authentication attempt. It never logs the key. A
// failure from a throttled source IP gets its own line. Both failure lines are
// rate-limited and report how many they suppressed, so failed attempts cannot
// flood stderr on the shared ingress. Success lines are not limited. detail
// names why an OIDC token was refused, never the token.
func (g *Gateway) logAuthEvent(ok bool, userName string, r *http.Request, detail string) {
	if !ok {
		ip := clientIP(r)
		if g.auth.authThrottled(ip) {
			if log, suppressed := g.auth.shouldLogThrottleEngaged(); log {
				g.logf("auth throttle: source %s exceeded %d failed attempts in the last %s%s", ip, authFailureLimit, authFailureWindow, suppressedSuffix(suppressed))
			}
			return
		}
		if log, suppressed := g.auth.shouldLogAuthFailure(); log {
			if detail != "" {
				detail = " (oidc: " + detail + ")"
			}
			g.logf("auth failed: %s %q from %s%s%s", r.Method, r.URL.Path, r.RemoteAddr, detail, suppressedSuffix(suppressed))
		}
		return
	}
	g.logf("auth ok: user %q %s %q", userName, r.Method, r.URL.Path)
}

// suppressedSuffix formats n (a logGate's own suppressed-event count,
// auth.go) as a log-line suffix, or "" when there is nothing to report.
func suppressedSuffix(n int64) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf(" (%d more suppressed since last log)", n)
}

// authEventUserName extracts u's name for logAuthEvent's userName
// argument, or "" when u is nil — identify's failure path, which never
// resolves a user.
func authEventUserName(u *user) string {
	if u == nil {
		return ""
	}
	return u.name
}

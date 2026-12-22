package traefikllmgateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strconv"
	"strings"
)

const (
	logHashDomain   = "llmgw-requestlog"
	bumpToolFail    = "toolFail"
	bumpRegenerate  = "regenerate"
	logHashSession  = "session"
	logHashAskField = "ask"
)

// requestLogRouter is what requestLog.router adds to the line of a routed request: hashes and small
// numbers, never prompt text or an id.
type requestLogRouter struct {
	SessionHash        string `json:"sessionHash,omitempty"`
	AskHash            string `json:"askHash,omitempty"`
	Score              *int   `json:"score,omitempty"`
	Margin             *int   `json:"margin,omitempty"`
	FloorCause         string `json:"floorCause,omitempty"`
	BumpCause          string `json:"bumpCause,omitempty"`
	CachedPromptTokens int64  `json:"cachedPromptTokens"`
}

// logHash is keyed with secret when there is one; without it a guess of the input can be checked.
func logHash(secret []byte, kind, value string) string {
	h := sha256.New()
	if len(secret) > 0 {
		h = hmac.New(sha256.New, secret)
	}
	for _, part := range []string{logHashDomain, kind, value} {
		_, _ = io.WriteString(h, part)
		_, _ = io.WriteString(h, sessionSep)
	}
	return hex.EncodeToString(h.Sum(nil)[:sessionHashBytes])
}

// smartBumpCause names why a session raised the tier; reason is the session's own.
func smartBumpCause(reason string, toolLoopTurn bool) string {
	switch {
	case reason != smartReasonBump:
		return ""
	case toolLoopTurn:
		return bumpToolFail
	}
	return bumpRegenerate
}

// logRouterDetail notes the routing facts of plan for the request log; off unless requestLog.router.
func (g *Gateway) logRouterDetail(rec *requestRecord, plan *routerPlan) {
	if rec == nil || !g.cfg.RequestLog.router() {
		return
	}
	var secret []byte
	if g.redisClient != nil {
		secret = []byte(g.redisClient.password)
	}
	d := &requestLogRouter{FloorCause: plan.floorCause, BumpCause: plan.bumpCause}
	if score, err := strconv.Atoi(plan.score); err == nil {
		margin := plan.margin
		d.Score, d.Margin = &score, &margin
	}
	if sc := plan.sess; sc != nil {
		// The digest is also the Redis key suffix, so it is hashed again.
		d.SessionHash = logHash(secret, logHashSession, sc.key[strings.LastIndexByte(sc.key, ':')+1:])
		if sc.next.askHash != 0 {
			d.AskHash = logHash(secret, logHashAskField, strconv.Itoa(sc.next.askHash))
		}
	}
	rec.router = d
}

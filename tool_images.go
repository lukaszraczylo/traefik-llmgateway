package traefikllmgateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// toolImageOmittedNote takes the place of a tool_result image that is not sent.
const toolImageOmittedNote = "[image omitted: the model did not accept it]"

const (
	refusedImageTTL    = time.Hour
	refusedImageModels = 256
)

// callTranslatedMessages sends one translated attempt and decides, for the model
// that serves it, whether tool_result images go with it.
func (g *Gateway) callTranslatedMessages(ctx context.Context, w http.ResponseWriter, adapter providerAdapter, req map[string]any, requestedModel string) (usage, error) {
	model, _ := req["model"].(string)
	vision := g.registry.candidateMeta(requestedModel, adapter.name(), model).Vision
	stripped, images := withoutToolResultImages(req)
	// Only an openai upstream can be a text-only server behind a generic API.
	oa, _ := adapter.(*openaiAdapter)
	switch {
	case vision != nil && !*vision:
		g.warnOmittedImages(images, adapter.name(), model)
		return g.sendTranslatedMessages(ctx, w, adapter, stripped, requestedModel)
	case oa == nil || images == 0:
		return g.sendTranslatedMessages(ctx, w, adapter, req, requestedModel)
	case vision == nil && oa.refusesToolImages(model, g.limiter.now()):
		g.warnOmittedImages(images, adapter.name(), model)
		result, err := g.sendTranslatedMessages(ctx, w, adapter, stripped, requestedModel)
		result.noStore = true
		return result, err
	}

	// A 500 is a provider failure only if it is not about the images, which the body tells later.
	var held []*http.Response
	first := ctx
	rec := attemptRecorderFromContext(ctx)
	if rec != nil {
		first = withAttemptRecorder(ctx, func(resp *http.Response, attemptErr error) {
			if resp != nil && resp.StatusCode == http.StatusInternalServerError {
				held = append(held, resp)
				return
			}
			rec(resp, attemptErr)
		})
	}
	result, err := g.sendTranslatedMessages(first, w, adapter, req, requestedModel)
	perr, ok := err.(*providerHTTPError)
	if !ok || !refusedImageInput(perr) {
		for _, resp := range held {
			rec(resp, nil)
		}
		return result, err
	}
	if cerr := ctx.Err(); cerr != nil {
		return result, fmt.Errorf("%w: %w", errUpstream, cerr)
	}
	g.warnf("messages route: provider %q model %q answered %d, so the gateway sends the request again without its %d tool_result image(s)", adapter.name(), model, perr.status, images)
	result, err = g.sendTranslatedMessages(ctx, w, adapter, stripped, requestedModel)
	if err == nil && vision == nil && namesNoImageInput(perr.body) {
		oa.rememberRefusedImages(model, g.limiter.now())
	}
	// The answer lacks the images, so it must not be cached for this request.
	result.noStore = true
	return result, err
}

func (g *Gateway) warnOmittedImages(images int, provider, model string) {
	if images > 0 {
		g.warnf("messages route: %d tool_result image(s) not sent to provider %q model %q, which does not accept images", images, provider, model)
	}
}

// noImageInputSignatures are lowercase fragments that say a model or server takes
// no image at all. A refusal of one image must not match.
var noImageInputSignatures = []string{
	"image input is not supported",
	"does not support image input",
	"does not support multimodal",
	"is not a multimodal model",
	"`image` input is not supported",
	"at most 0 image(s)",
	"image_url is only supported by certain models",
	"unknown variant `image_url`",
}

func namesNoImageInput(body []byte) bool {
	text := strings.ToLower(string(body))
	for _, signature := range noImageInputSignatures {
		if strings.Contains(text, signature) {
			return true
		}
	}
	return false
}

// refusesToolImages reports whether model refused tool_result images recently.
func (a *openaiAdapter) refusesToolImages(model string, now time.Time) bool {
	a.upstreamMu.Lock()
	defer a.upstreamMu.Unlock()
	until, ok := a.refusedImages[model]
	return ok && now.Before(until)
}

func (a *openaiAdapter) rememberRefusedImages(model string, now time.Time) {
	a.upstreamMu.Lock()
	defer a.upstreamMu.Unlock()
	if a.refusedImages == nil {
		a.refusedImages = make(map[string]time.Time)
	}
	if _, ok := a.refusedImages[model]; !ok && len(a.refusedImages) >= refusedImageModels {
		// One TTL for all entries, so the earliest expiry is the oldest or an expired one.
		oldest := ""
		var at time.Time
		for m, until := range a.refusedImages {
			if at.IsZero() || until.Before(at) {
				oldest, at = m, until
			}
		}
		delete(a.refusedImages, oldest)
	}
	a.refusedImages[model] = now.Add(refusedImageTTL)
}

// refusedImageInput reports whether perr can mean that the upstream does not take these images.
func refusedImageInput(perr *providerHTTPError) bool {
	// An overflow belongs to the router, which can move to a larger model with the images.
	if isContextOverflowBody(perr.body) {
		return false
	}
	switch perr.status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return true
	case http.StatusInternalServerError:
		text := strings.ToLower(string(perr.body))
		return strings.Contains(text, "image") || strings.Contains(text, "multimodal")
	}
	return false
}

// mergeToolRuns joins a user message that ends with a tool_result to the next one
// that starts with one, so the images of the run follow all its tool messages.
func mergeToolRuns(msgs []any) []any {
	out := make([]any, 0, len(msgs))
	// run is the gateway's own copy of the last message. Only its content is appended to,
	// because the client's request is used again on failover and on an image retry.
	var run map[string]any
	for _, m := range msgs {
		if n := len(out); n > 0 {
			var prev map[string]any
			prev, _ = out[n-1].(map[string]any)
			var next map[string]any
			next, _ = m.(map[string]any)
			var head []any
			head, _ = prev["content"].([]any)
			var tail []any
			tail, _ = next["content"].([]any)
			if prev["role"] == "user" && next["role"] == "user" &&
				len(head) > 0 && len(tail) > 0 && isToolResult(head[len(head)-1]) && isToolResult(tail[0]) {
				if run == nil {
					run = copyMap(prev)
					run["content"] = append([]any{}, head...)
					out[n-1] = run
				}
				// One copy per run: a copy per message is quadratic.
				var content []any
				content, _ = run["content"].([]any)
				run["content"] = append(content, tail...)
				continue
			}
		}
		run = nil
		out = append(out, m)
	}
	return out
}

func isToolResult(block any) bool {
	b, _ := block.(map[string]any)
	return b["type"] == "tool_result"
}

// withoutToolResultImages returns req with every tool_result image replaced by a
// note, and the number of base64 images, which are the ones that would be sent.
func withoutToolResultImages(req map[string]any) (map[string]any, int) {
	msgs, _ := req["messages"].([]any)
	outMsgs := make([]any, len(msgs))
	sent := 0
	for i, m := range msgs {
		outMsgs[i] = m
		var msg map[string]any
		msg, _ = m.(map[string]any)
		var blocks []any
		blocks, _ = msg["content"].([]any)
		outBlocks := make([]any, len(blocks))
		changed := false
		for j, b := range blocks {
			outBlocks[j] = b
			var block map[string]any
			block, _ = b.(map[string]any)
			if block["type"] != "tool_result" {
				continue
			}
			result, n, found := omitResultImages(block)
			if found {
				outBlocks[j], changed = result, true
				sent += n
			}
		}
		if changed {
			copied := copyMap(msg)
			copied["content"] = outBlocks
			outMsgs[i] = copied
		}
	}
	out := copyMap(req)
	out["messages"] = outMsgs
	return out, sent
}

func omitResultImages(block map[string]any) (map[string]any, int, bool) {
	content, _ := block["content"].([]any)
	out := make([]any, 0, len(content))
	sent := 0
	found, text := false, false
	for _, c := range content {
		var part map[string]any
		part, _ = c.(map[string]any)
		if part["type"] != "image" {
			if _, ok := part["text"].(string); ok {
				text = true
			}
			out = append(out, c)
			continue
		}
		found = true
		var src map[string]any
		src, _ = part["source"].(map[string]any)
		if src["type"] == "base64" {
			sent++
		}
	}
	if !found {
		return nil, 0, false
	}
	note := toolImageOmittedNote
	if text {
		note = "\n" + note
	}
	result := copyMap(block)
	result["content"] = append(out, map[string]any{"type": "text", "text": note})
	return result, sent, true
}

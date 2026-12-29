package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
)

// The unified media routes. Audio goes only to openai-type providers; images
// also to gemini (translated to Imagen). anthropic answers 501.
const (
	imagesGenerationsPath   = "/v1/images/generations"
	audioSpeechPath         = "/v1/audio/speech"
	audioTranscriptionsPath = "/v1/audio/transcriptions"
)

// maxMultipartModelFieldBytes caps the "model" form field read by
// extractMultipartModel.
const maxMultipartModelFieldBytes = 4096

// decodeMediaJSONRequest reads at most maxRequestBytes, decodes a JSON object
// and takes "model", holding a body slot for this step only. It has written 400
// or 413 when ok is false.
func (g *Gateway) decodeMediaJSONRequest(sw *statusTrackingWriter, r *http.Request) (map[string]any, string, bool) {
	var req map[string]any
	release, admitted := g.acquireBodyAdmission(r.Context(), sw, writeOAIError)
	defer release()
	if !admitted {
		return nil, "", false
	}

	body, oversize, err := readCapped(r.Body, maxRequestBytes)
	if err != nil {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return nil, "", false
	}
	if oversize {
		writeOAIError(sw, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
		return nil, "", false
	}
	if err = decodeJSONKeepNumbers(body, &req); err != nil {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid JSON body")
		return nil, "", false
	}
	if err = checkGatewayKeys(req); err != nil {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, "", false
	}
	model, _ := req["model"].(string)
	if model == "" {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "model is required")
		return nil, "", false
	}
	return req, model, true
}

// resolveMediaModel resolves and authorizes the model. A failure has written
// its response. Rate limits are checked earlier, by admitRequestForRoute,
// before the body is read.
func (g *Gateway) resolveMediaModel(sw *statusTrackingWriter, grp *group, requestedModel string) (adapter providerAdapter, upstreamModel string, ok bool) {
	adapter, upstreamModel, _, err := g.registry.resolve(requestedModel, grp)
	if err != nil {
		writeModelResolveError(sw, err)
		return nil, "", false
	}
	return adapter, upstreamModel, true
}

// handleImagesGenerations implements POST /v1/images/generations. Images are
// never cached or cost-accounted; only request counters move.
func (g *Gateway) handleImagesGenerations(w http.ResponseWriter, r *http.Request, u *user, grp *group) {
	sw := &statusTrackingWriter{ResponseWriter: w}

	scopes, ok := g.admitRequestForRoute(r.Context(), sw, u, grp, writeOAIError, routeImages, 0, "")
	if !ok {
		return
	}

	req, requestedModel, ok := g.decodeMediaJSONRequest(sw, r)
	if !ok {
		return
	}
	rec := recordOf(r.Context())
	rec.setModel(requestedModel, false)
	adapter, upstreamModel, ok := g.resolveMediaModel(sw, grp, requestedModel)
	if !ok {
		return
	}
	if selectorField(req) != "" && refusesSelectors(grp, adapter.name(), scopes) {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", selectorRefusal)
		return
	}
	req["model"] = upstreamModel

	// Attempt accounting, as in runUnified.
	ctx, endUpstream := g.trackUpstream(r.Context(), sw, adapter.name(), upstreamModel)
	defer endUpstream()
	// Latency, as in runUnified.
	var latSample latencySample
	var hasLat bool
	if metricsEnabled(g.cfg) || g.limiter.statsLatency {
		ctx = withLatencyRecorder(ctx, func(sample latencySample) {
			latSample = sample
			hasLat = true
			if metricsEnabled(g.cfg) {
				g.recordLatency(adapter.name(), upstreamModel, sample)
			}
		})
	}
	rec.setAttempt(adapter.name(), upstreamModel)
	if _, err := adapter.imagesGeneration(ctx, sw, req); err != nil {
		err = sw.clientError(err)
		g.recordUpstreamEvent(scopes, upstreamModel, adapter.name(), routeImages, err, rec.requestID())
		rec.setUpstreamError(adapter.name(), err)
		g.handleAdapterError(sw, rec.nameDeadline(err), adapter.name())
		return
	}
	g.recordMediaModelUsage(adapter.name(), upstreamModel, latSample, hasLat)
}

// handleAudioSpeech implements POST /v1/audio/speech and streams the binary
// reply. The body is re-marshaled with the upstream model id.
func (g *Gateway) handleAudioSpeech(w http.ResponseWriter, r *http.Request, u *user, grp *group) {
	sw := &statusTrackingWriter{ResponseWriter: w}

	scopes, ok := g.admitRequestForRoute(r.Context(), sw, u, grp, writeOAIError, routeAudioSpeech, 0, "")
	if !ok {
		return
	}

	req, requestedModel, ok := g.decodeMediaJSONRequest(sw, r)
	if !ok {
		return
	}
	rec := recordOf(r.Context())
	rec.setModel(requestedModel, false)
	adapter, upstreamModel, ok := g.resolveMediaModel(sw, grp, requestedModel)
	if !ok {
		return
	}
	if selectorField(req) != "" && refusesSelectors(grp, adapter.name(), scopes) {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", selectorRefusal)
		return
	}
	req["model"] = upstreamModel
	// A client can send "__alias" itself; do not forward it.
	delete(req, gatewayAliasKey)

	body, err := json.Marshal(req)
	if err != nil {
		// Defensive: a decoded map always re-marshals.
		g.errorf("audio speech: re-marshal request: %v", err)
		writeOAIError(sw, http.StatusInternalServerError, "server_error", "internal error")
		return
	}

	// Attempt accounting, as in runUnified.
	ctx, endUpstream := g.trackUpstream(r.Context(), sw, adapter.name(), upstreamModel)
	defer endUpstream()
	// Latency, as in runUnified.
	var latSample latencySample
	var hasLat bool
	if metricsEnabled(g.cfg) || g.limiter.statsLatency {
		ctx = withLatencyRecorder(ctx, func(sample latencySample) {
			latSample = sample
			hasLat = true
			if metricsEnabled(g.cfg) {
				g.recordLatency(adapter.name(), upstreamModel, sample)
			}
		})
	}
	rec.setAttempt(adapter.name(), upstreamModel)
	if _, err := adapter.audioSpeech(ctx, sw, body, "application/json"); err != nil {
		err = sw.clientError(err)
		g.recordUpstreamEvent(scopes, upstreamModel, adapter.name(), routeAudioSpeech, err, rec.requestID())
		rec.setUpstreamError(adapter.name(), err)
		g.handleAdapterError(sw, rec.nameDeadline(err), adapter.name())
		return
	}
	g.recordMediaModelUsage(adapter.name(), upstreamModel, latSample, hasLat)
}

// handleAudioTranscriptions implements POST /v1/audio/transcriptions. The
// multipart body is replayed unchanged when its "model" already is the upstream
// id, else rebuilt (rewriteMultipartModel) so an alias never reaches the
// provider.
func (g *Gateway) handleAudioTranscriptions(w http.ResponseWriter, r *http.Request, u *user, grp *group) {
	sw := &statusTrackingWriter{ResponseWriter: w}

	scopes, ok := g.admitRequestForRoute(r.Context(), sw, u, grp, writeOAIError, routeAudioTranscriptions, 0, "")
	if !ok {
		return
	}

	body, oversize, admitted, err := g.readAdmittedCapped(r.Context(), sw, r.Body, maxRequestBytes)
	if !admitted {
		return
	}
	if err != nil {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return
	}
	if oversize {
		writeOAIError(sw, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
		return
	}

	contentType := r.Header.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid Content-Type")
		return
	}
	if mediaType != "multipart/form-data" {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "Content-Type must be multipart/form-data")
		return
	}
	boundary := params["boundary"]
	if boundary == "" {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "missing multipart boundary")
		return
	}

	// Three distinct errors: duplicate "model" is ambiguous, an unparsable body
	// was never evaluated, and only a parsed body without the part is missing a
	// model.
	requestedModel, err := extractMultipartModel(body, boundary)
	switch {
	case errors.Is(err, errDuplicateModelField):
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "duplicate model field")
		return
	case errors.Is(err, errModelFieldCase):
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", `form field "model" must be spelled exactly`)
		return
	case errors.Is(err, errPartDisposition):
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "each multipart part needs one form-data Content-Disposition with a name")
		return
	case err != nil:
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "malformed multipart body")
		return
	case requestedModel == "":
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}

	rec := recordOf(r.Context())
	rec.setModel(requestedModel, false)
	adapter, upstreamModel, ok := g.resolveMediaModel(sw, grp, requestedModel)
	if !ok {
		return
	}

	if refusesSelectors(grp, adapter.name(), scopes) && hasMultipartSelector(body, boundary) {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", selectorRefusal)
		return
	}

	uploadBody := body
	uploadContentType := contentType
	if upstreamModel != requestedModel {
		rebuilt, rebuiltContentType, rerr := rewriteMultipartModel(body, boundary, upstreamModel)
		if rerr != nil {
			g.errorf("audio transcriptions: rewrite multipart model field: %v", rerr)
			writeOAIError(sw, http.StatusInternalServerError, "server_error", "internal error")
			return
		}
		uploadBody = rebuilt
		uploadContentType = rebuiltContentType
	}

	// Attempt accounting, as in runUnified.
	ctx, endUpstream := g.trackUpstream(r.Context(), sw, adapter.name(), upstreamModel)
	defer endUpstream()
	// Latency, as in runUnified.
	var latSample latencySample
	var hasLat bool
	if metricsEnabled(g.cfg) || g.limiter.statsLatency {
		ctx = withLatencyRecorder(ctx, func(sample latencySample) {
			latSample = sample
			hasLat = true
			if metricsEnabled(g.cfg) {
				g.recordLatency(adapter.name(), upstreamModel, sample)
			}
		})
	}
	rec.setAttempt(adapter.name(), upstreamModel)
	if _, err := adapter.audioTranscription(ctx, sw, uploadBody, uploadContentType); err != nil {
		err = sw.clientError(err)
		g.recordUpstreamEvent(scopes, upstreamModel, adapter.name(), routeAudioTranscriptions, err, rec.requestID())
		rec.setUpstreamError(adapter.name(), err)
		g.handleAdapterError(sw, rec.nameDeadline(err), adapter.name())
		return
	}
	g.recordMediaModelUsage(adapter.name(), upstreamModel, latSample, hasLat)
}

// recordMediaModelUsage adds the per-model request count (and latency) for a
// successful media call; err == nil means a 2xx was forwarded. No user, group
// or total scopes: admission already counted them, and media is not token- or
// cost-accounted.
func (g *Gateway) recordMediaModelUsage(providerName, upstreamModel string, lat latencySample, hasLat bool) {
	canonical := providerModelScopeID(providerName, upstreamModel)
	extras := accountExtras{provider: providerName}
	if hasLat {
		extras.lat = lat
		extras.hasLat = true
	}
	g.limiter.accountWith(withModelScope(nil, canonical), usage{}, 0, extras)
}

// readAdmittedCapped runs readCapped under a body-admission slot and releases
// it even on panic. admitted false means a 503 was written.
func (g *Gateway) readAdmittedCapped(ctx context.Context, sw *statusTrackingWriter, r io.Reader, limit int64) (body []byte, oversize, admitted bool, err error) {
	release, admitted := g.acquireBodyAdmission(ctx, sw, writeOAIError)
	defer release()
	if !admitted {
		return nil, false, false, nil
	}
	body, oversize, err = readCapped(r, limit)
	return body, oversize, true, err
}

// readCapped reads up to limit+1 bytes and reports oversize. A truncated
// multipart body often still parses, which would send cut audio upstream, so
// the cap is reported as 413.
func readCapped(r io.Reader, limit int64) ([]byte, bool, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(body)) > limit {
		return body[:limit], true, nil
	}
	return body, false, nil
}

// errDuplicateModelField rejects two "model" parts: parsers differ on which
// wins.
var errDuplicateModelField = errors.New("multipart body has more than one model field")

// errModelFieldCase marks a part a lenient upstream can read as "model" though
// this gateway does not.
var errModelFieldCase = errors.New("multipart body has a variant of the model field")

// formFieldBase is a field name without its "[...]" suffix.
func formFieldBase(name string) string {
	if at := strings.IndexByte(name, '['); at >= 0 {
		return name[:at]
	}
	return name
}

// hasMultipartSelector reports a selector field in a body that
// extractMultipartModel already parsed.
func hasMultipartSelector(body []byte, boundary string) bool {
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		part, err := mr.NextPart()
		if err != nil {
			return !errors.Is(err, io.EOF)
		}
		name := part.FormName()
		_ = part.Close() //nolint:errcheck // read-side close; nothing actionable on failure
		if isSelectorKey(formFieldBase(name)) {
			return true
		}
	}
}

// errPartDisposition marks a part that upstream parsers can name differently
// from this gateway, which would let it carry a model past the allowlist.
var errPartDisposition = errors.New("multipart part has an ambiguous Content-Disposition")

// strictDisposition reports whether a part has exactly one Content-Disposition
// header, of type form-data, with a non-empty plain name.
func strictDisposition(values []string) bool {
	if len(values) != 1 {
		return false
	}
	disposition, params, err := mime.ParseMediaType(values[0])
	if err != nil || disposition != "form-data" || params["name"] == "" {
		return false
	}
	return !hasExtendedName(values[0])
}

// hasExtendedName finds a name* parameter in the raw header, because
// mime.ParseMediaType folds it into name. Quoted text is skipped.
func hasExtendedName(header string) bool {
	quoted := false
	for i := 0; i < len(header); i++ {
		switch header[i] {
		case '\\':
			if quoted {
				i++
			}
		case '"':
			quoted = !quoted
		case ';':
			if !quoted && strings.HasPrefix(strings.ToLower(strings.TrimSpace(header[i+1:])), "name*") {
				return true
			}
		}
	}
	return false
}

// extractMultipartModel returns the "model" form field, "" when absent. body is
// not modified. It scans every part, so a later duplicate is caught.
func extractMultipartModel(body []byte, boundary string) (string, error) {
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	found := false
	var model string
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return model, nil
		}
		if err != nil {
			return "", err
		}
		if !strictDisposition(part.Header["Content-Disposition"]) {
			_ = part.Close() //nolint:errcheck // read-side close; nothing actionable on failure
			return "", errPartDisposition
		}
		if name := part.FormName(); name != "model" {
			_ = part.Close() //nolint:errcheck // read-side close; nothing actionable on failure
			if strings.EqualFold(formFieldBase(name), "model") {
				return "", errModelFieldCase
			}
			continue
		}
		if found {
			_ = part.Close() //nolint:errcheck // read-side close; nothing actionable on failure
			return "", errDuplicateModelField
		}
		val, err := io.ReadAll(io.LimitReader(part, maxMultipartModelFieldBytes))
		_ = part.Close() //nolint:errcheck // read-side close; nothing actionable on failure
		if err != nil {
			return "", err
		}
		model = string(val)
		found = true
	}
}

// rewriteMultipartModel rebuilds body with "model" set to upstreamModel,
// keeping the other parts and their order. The boundary is new, so send the
// returned contentType.
func rewriteMultipartModel(body []byte, boundary, upstreamModel string) ([]byte, string, error) {
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	var buf bytes.Buffer
	// Grow once: the result is about the size of body.
	buf.Grow(len(body) + 512)
	mw := multipart.NewWriter(&buf)

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", err
		}

		pw, err := mw.CreatePart(part.Header)
		if err != nil {
			_ = part.Close() //nolint:errcheck // read-side close; nothing actionable on failure
			return nil, "", err
		}

		if part.FormName() == "model" {
			_, err = pw.Write([]byte(upstreamModel))
		} else {
			_, err = io.Copy(pw, part)
		}
		_ = part.Close() //nolint:errcheck // read-side close; nothing actionable on failure
		if err != nil {
			return nil, "", err
		}
	}

	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

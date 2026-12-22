package traefikllmgateway

import (
	"net/url"
	"path"
	"strings"
)

// pathModelSource says where the upstream reads the model of a passthrough request.
type pathModelSource int

const (
	modelInBody    pathModelSource = iota // the path names no model
	modelInPath                           // the path names it, whatever the body says
	modelAmbiguous                        // no single reading: a restricted grant is refused
)

// passthroughPathModel resolves the model the upstream takes from rest, the
// escaped path behind the provider name.
func passthroughPathModel(providerType, rest string) (string, pathModelSource) {
	if providerType == providerTypeGemini {
		return geminiPathModel(rest)
	}
	var segs []string
	dirty := false
	for _, raw := range strings.Split(strings.TrimSuffix(rest, "/"), "/") {
		seg := unescapeSegment(raw)
		if strings.Contains(seg, "/") {
			dirty = true
		}
		// An upstream can merge or decode these differently.
		for _, part := range strings.Split(seg, "/") {
			if part == "" || part == "." {
				dirty = true
				continue
			}
			segs = append(segs, part)
		}
	}
	model, found := "", 0
	for i := 0; i+1 < len(segs); i++ {
		switch strings.ToLower(segs[i]) {
		case "run":
			// A run model id holds slashes: it is the whole remainder.
			model = strings.Join(segs[i+1:], "/")
			found++
			i = len(segs)
		case "deployments", "engines":
			model = segs[i+1]
			found++
			i++
		}
	}
	switch {
	case found == 0:
		return "", modelInBody
	case found > 1 || dirty:
		return "", modelAmbiguous
	}
	return model, modelInPath
}

// geminiPathModel accepts only the whole path "{version}/models/{id}:{verb}".
func geminiPathModel(rest string) (string, pathModelSource) {
	segs := strings.Split(rest, "/")
	if len(segs) != 3 || !strings.HasPrefix(segs[0], "v") || unescapeSegment(segs[1]) != "models" {
		return "", modelAmbiguous
	}
	id, verb, ok := strings.Cut(unescapeSegment(segs[2]), ":")
	if !ok || id == "" || verb == "" || strings.Contains(id, "/") || strings.ContainsAny(verb, ":/") {
		return "", modelAmbiguous
	}
	return id, modelInPath
}

func unescapeSegment(s string) string {
	if u, err := url.PathUnescape(s); err == nil {
		return u
	}
	return s
}

// isGenerationPath reports a path that is known to run a generation model.
func isGenerationPath(rest string) bool {
	p := strings.ToLower(path.Clean("/" + unescapeSegment(rest)))
	switch p[strings.LastIndex(p, "/")+1:] {
	case "completions", "responses", "messages":
		return true
	}
	return strings.HasSuffix(p, ":generatecontent") || strings.HasSuffix(p, ":streamgeneratecontent")
}

// ownBareModel strips the addressed provider's prefix only: the body goes
// upstream unchanged, so another provider's prefix is part of the model id.
func ownBareModel(providerName, model string) string {
	if bare := strings.TrimPrefix(model, providerName+"/"); bare != "" {
		return bare
	}
	return model
}

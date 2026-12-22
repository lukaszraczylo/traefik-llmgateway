package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	traefikllmgateway "github.com/lukaszraczylo/traefik-llmgateway"
)

const (
	redacted = "[redacted]"
	// minSecretLen keeps redaction from replacing fragments that occur in ordinary text.
	minSecretLen = 4
)

var urlUserinfo = regexp.MustCompile(`://[^/\s"]*@`)

// checkConfig decodes and constructs the gateway for the config at path, serves nothing and contacts no upstream.
func checkConfig(ctx context.Context, path, name string, out io.Writer, log *logger) error {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied config path
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	if err = buildOffline(ctx, path, name, raw, log); err != nil {
		doc := raw
		if j, jerr := yamlToJSON(raw); jerr == nil {
			doc = j
		}
		return errors.New(redact(err.Error(), doc))
	}
	_, err = fmt.Fprintf(out, "config %s: ok\n", path)
	return err
}

func buildOffline(ctx context.Context, path, name string, raw []byte, log *logger) error {
	cfg, err := decodeConfig(path, raw)
	if err != nil {
		// The decoder's own message quotes a mistyped number, which may be a key.
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			return fmt.Errorf("config %s: field %s must be of type %s", path, te.Field, te.Type)
		}
		return err
	}
	logConfigWarnings(cfg, log)
	// Discovery is the only upstream call construction makes; its settings are still validated.
	for _, p := range cfg.Providers {
		if p != nil {
			p.Discovery = false
		}
	}
	// The startup ping would be a network call too.
	if err = os.Setenv(telemetryOptOutVars[0], "1"); err != nil {
		return err
	}
	h, err := traefikllmgateway.New(traefikllmgateway.CheckContext(ctx), terminalHandler(), cfg, name)
	if err != nil {
		return fmt.Errorf("construct gateway: %w", err)
	}
	closeGateway(h, log)
	return nil
}

// redact removes URL userinfo and every secret value the config names from msg.
func redact(msg string, doc []byte) string {
	var tree any
	if json.Unmarshal(doc, &tree) == nil {
		for _, s := range secretValues(tree, false) {
			if len(s) >= minSecretLen {
				msg = strings.ReplaceAll(msg, s, redacted)
			}
		}
	}
	return urlUserinfo.ReplaceAllString(msg, "://"+redacted+"@")
}

// secretValues collects the literal and resolved values held under secret-like keys.
func secretValues(v any, secret bool) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			k = strings.ToLower(k)
			isSecret := strings.Contains(k, "apikey") || strings.Contains(k, "password") ||
				strings.Contains(k, "secret") || strings.HasSuffix(k, "token")
			out = append(out, secretValues(child, secret || isSecret)...)
		}
	case []any:
		for _, child := range t {
			out = append(out, secretValues(child, secret)...)
		}
	case string:
		if !secret {
			return nil
		}
		if name, ok := strings.CutPrefix(t, "env:"); ok {
			return []string{os.Getenv(name)}
		}
		if path, ok := strings.CutPrefix(t, "file:"); ok {
			b, err := os.ReadFile(path) // #nosec G304 -- operator-supplied secret path
			if err != nil {
				return nil
			}
			return []string{strings.TrimSpace(string(b))}
		}
		return []string{t}
	}
	return out
}

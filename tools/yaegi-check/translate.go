// This file probes request translation under Yaegi: the json.Number type switches that keep large integers
// exact, and the thought signature carried in a tool call id.
package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/traefik/yaegi/interp"
)

const (
	// trBigInt is 2^53+1, the first integer a float64 cannot hold.
	trBigInt = "9007199254740993"
	// trSignedID is a tool call id carrying the thought signature "sig".
	trSignedID = "call_1__tsig__c2ln"
)

func trRequest() map[string]any {
	return map[string]any{
		"model":      "m",
		"max_tokens": json.Number(trBigInt),
		"messages": []any{
			map[string]any{"role": "user", "content": "u"},
			map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"id":       trSignedID,
				"function": map[string]any{"name": "f", "arguments": `{"n":` + trBigInt + `}`},
			}}},
		},
	}
}

// exerciseTranslate checks that both translators forward large integers and place the signature.
func exerciseTranslate(i *interp.Interpreter, pkgName string) error {
	for name, want := range map[string][]string{
		"anthropicRequestFromOpenAI": {`"max_tokens":` + trBigInt, `"n":` + trBigInt, `"id":"call_1"`},
		"geminiRequestFromOpenAI":    {`"maxOutputTokens":` + trBigInt, `"n":` + trBigInt, `"thoughtSignature":"sig"`},
	} {
		fn, err := i.Eval(pkgName + "." + name)
		if err != nil {
			return fmt.Errorf("translate probe: resolve %s under yaegi: %w", name, err)
		}
		res := fn.Call([]reflect.Value{reflect.ValueOf(trRequest())})
		if len(res) != 2 || !res[1].IsNil() {
			return fmt.Errorf("translate probe: %s failed: %v", name, res)
		}
		b, err := json.Marshal(res[0].Interface())
		if err != nil {
			return fmt.Errorf("translate probe: marshal %s output: %w", name, err)
		}
		for _, w := range want {
			if !strings.Contains(string(b), w) {
				return fmt.Errorf("translate probe: %s output lacks %s: %s", name, w, b)
			}
		}
	}
	v, err := i.Eval(pkgName + `.openAIRequestFromAnthropic(map[string]any{"output_config": map[string]any{"format": map[string]any{"type": "json_schema", "schema": map[string]any{"type": "object"}}}})`)
	if err != nil {
		return fmt.Errorf("translate probe: output_config under yaegi: %w", err)
	}
	b, err := json.Marshal(v.Interface())
	if err != nil {
		return fmt.Errorf("translate probe: marshal output_config result: %w", err)
	}
	if want := `"response_format":{"json_schema":{"name":"response","schema":{"type":"object"}},"type":"json_schema"}`; !strings.Contains(string(b), want) {
		return fmt.Errorf("translate probe: output_config was not mapped: %s", b)
	}
	fmt.Println("yaegi-check: large integers and thought signatures survived translation under the interpreter")
	return nil
}

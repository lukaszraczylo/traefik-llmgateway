package traefikllmgateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// --- unit: mcpAcceptsSSE / mcpNegotiateFormat ---

// TestMcpAcceptsSSE: Accept parsing handles q-values, lists, case and several header lines, and must not match
// "text/event-stream" as a substring of another type.
func TestMcpAcceptsSSE(t *testing.T) {
	cases := []struct {
		name    string
		headers []string // one or more "Accept:" header LINES
		want    bool
	}{
		{name: "no Accept header at all", headers: nil, want: false},
		{name: "empty Accept header", headers: []string{""}, want: false},
		{name: "application/json alone", headers: []string{"application/json"}, want: false},
		{name: "exact text/event-stream alone", headers: []string{"text/event-stream"}, want: true},
		{
			name:    "production reproduction: application/json, text/event-stream",
			headers: []string{"application/json, text/event-stream"},
			want:    true,
		},
		{name: "different case", headers: []string{"TEXT/EVENT-STREAM"}, want: true},
		{name: "mixed case", headers: []string{"Text/Event-Stream"}, want: true},
		{name: "q-value parameter", headers: []string{"text/event-stream;q=0.9"}, want: true},
		{name: "q-value with space before it", headers: []string{"text/event-stream ;q=0.9"}, want: true},
		{
			name:    "q-values on both types, SSE not preferred but still acceptable",
			headers: []string{"application/json;q=0.1, text/event-stream;q=0.9"},
			want:    true,
		},
		{name: "extra whitespace around the comma-separated element", headers: []string{"application/json ,  text/event-stream  "}, want: true},
		{name: "wildcard alone does not count as an explicit SSE request", headers: []string{"*/*"}, want: false},
		{
			name:    "near-miss type must not substring-match",
			headers: []string{"application/x-text/event-stream-foo"},
			want:    false,
		},
		{
			name:    "near-miss type alongside a real other type",
			headers: []string{"application/json, application/x-text/event-stream-foo"},
			want:    false,
		},
		{
			name:    "two separate Accept header lines, second carries the real token",
			headers: []string{"application/json", "text/event-stream"},
			want:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, federatedMCPPath, nil)
			for _, h := range tc.headers {
				req.Header.Add("Accept", h)
			}
			if got := mcpAcceptsSSE(req); got != tc.want {
				t.Errorf("mcpAcceptsSSE(Accept=%v) = %v, want %v", tc.headers, got, tc.want)
			}
		})
	}
}

// TestMcpNegotiateFormat_StarStar_YieldsJSON: "*/*" gets JSON; a caller must ask for SSE.
func TestMcpNegotiateFormat_StarStar_YieldsJSON(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, federatedMCPPath, nil)
	req.Header.Set("Accept", "*/*")
	if got := mcpNegotiateFormat(req); got != mcpResponseJSON {
		t.Errorf("mcpNegotiateFormat(Accept: */*) = %v, want mcpResponseJSON — \"*/*\" states no specific preference and must not flip this route's default framing", got)
	}
}

// --- default framing: exact JSON bytes ---
//
// The literals pin the envelope field order, the trailing newline of json.Encoder and the Content-Type of the
// non-SSE path.
func TestHandleMCPFederated_DefaultFraming_ByteIdenticalToBaseline(t *testing.T) {
	cases := []struct {
		name      string
		buildTest func(t *testing.T) (http.Handler, *http.Request)
		accept    string // "" means no Accept header at all
		wantBody  string
	}{
		{
			name:     "ping, no Accept header",
			wantBody: `{"jsonrpc":"2.0","result":{},"id":1}` + "\n",
			buildTest: func(t *testing.T) (http.Handler, *http.Request) {
				cfg := newFederationTestConfig("http://alpha.invalid", "http://beta.invalid", false)
				h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				return h, newFederatedRequest(t, "sk-alice", jsonrpcRequest{JSONRPC: jsonrpcVersion, Method: "ping", ID: json.RawMessage("1")})
			},
		},
		{
			name:     "malformed body parse error, Accept: application/json",
			accept:   "application/json",
			wantBody: `{"error":{"message":"parse error","code":-32700},"jsonrpc":"2.0","id":null}` + "\n",
			buildTest: func(t *testing.T) (http.Handler, *http.Request) {
				cfg := newFederationTestConfig("http://alpha.invalid", "http://beta.invalid", false)
				h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				req := httptest.NewRequest(http.MethodPost, federatedMCPPath, strings.NewReader("not json"))
				req.Header.Set("Authorization", "Bearer sk-alice")
				return h, req
			},
		},
		{
			name:     "initialize default version, no Accept header",
			wantBody: `{"jsonrpc":"2.0","result":{"capabilities":{"tools":{}},"protocolVersion":"2025-11-25","serverInfo":{"name":"traefik-llmgateway","version":"0.0.0-dev"}},"id":1}` + "\n",
			buildTest: func(t *testing.T) (http.Handler, *http.Request) {
				cfg := newFederationTestConfig("http://alpha.invalid", "http://beta.invalid", false)
				h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				return h, newFederatedRequest(t, "sk-alice", jsonrpcRequest{JSONRPC: jsonrpcVersion, Method: "initialize", ID: json.RawMessage("1")})
			},
		},
		{
			// Tools round-trip as map[string]json.RawMessage, so their keys marshal in sorted order.
			name:     "tools/list two-server aggregate, Accept: application/json",
			accept:   "application/json",
			wantBody: `{"jsonrpc":"2.0","result":{"tools":[{"description":"alpha's tool","name":"alpha_lookup"},{"description":"beta's tool","name":"beta_search"}]},"id":42}` + "\n",
			buildTest: func(t *testing.T) (http.Handler, *http.Request) {
				alpha := newMockJSONRPCServer(t, []mcpTool{{Name: "lookup", Description: "alpha's tool"}})
				beta := newMockJSONRPCServer(t, []mcpTool{{Name: "search", Description: "beta's tool"}})
				cfg := newFederationTestConfig(alpha.srv.URL, beta.srv.URL, false)
				h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				return h, newFederatedRequest(t, "sk-alice", jsonrpcRequest{JSONRPC: jsonrpcVersion, Method: "tools/list", ID: json.RawMessage("42")})
			},
		},
		{
			name:     "tools/call unknown prefix error, no Accept header",
			wantBody: `{"error":{"message":"unknown tool: nosuch_tool","code":-32602},"jsonrpc":"2.0","id":9}` + "\n",
			buildTest: func(t *testing.T) (http.Handler, *http.Request) {
				cfg := newFederationTestConfig("http://alpha.invalid", "http://beta.invalid", false)
				h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				params, _ := json.Marshal(mcpToolCallParams{Name: "nosuch_tool"})
				return h, newFederatedRequest(t, "sk-alice", jsonrpcRequest{JSONRPC: jsonrpcVersion, Method: "tools/call", ID: json.RawMessage("9"), Params: params})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, req := tc.buildTest(t)
			if tc.accept != "" {
				req.Header.Set("Accept", tc.accept)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want %q (default framing must not change)", ct, "application/json")
			}
			if rec.Body.String() != tc.wantBody {
				t.Errorf("body = %q, want the exact pre-negotiation baseline byte sequence %q", rec.Body.String(), tc.wantBody)
			}
		})
	}
}

// --- SSE: an explicit request gets SSE framing with its terminator ---

// TestHandleMCPFederated_ProductionRepro_ToolsListAcceptEventStream: "Accept: application/json,
// text/event-stream" must get SSE. A plain JSON reply made a real client fail with "no data line in SSE
// response".
func TestHandleMCPFederated_ProductionRepro_ToolsListAcceptEventStream(t *testing.T) {
	alpha := newMockJSONRPCServer(t, []mcpTool{{Name: "lookup", Description: "alpha's tool"}})
	beta := newMockJSONRPCServer(t, []mcpTool{{Name: "search", Description: "beta's tool"}})
	cfg := newFederationTestConfig(alpha.srv.URL, beta.srv.URL, false)
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := newFederatedRequest(t, "sk-alice", jsonrpcRequest{JSONRPC: jsonrpcVersion, Method: "tools/list", ID: json.RawMessage("42")})
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want %q", ct, "text/event-stream")
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("Cache-Control = %q, want %q", cc, "no-cache")
	}

	body := rec.Body.String()
	dataLine, ok := extractSingleSSEDataLine(t, body)
	if !ok {
		t.Fatalf("body has no parseable \"data:\" line: %q", body)
	}
	var got jsonrpcResponse
	if err := json.Unmarshal([]byte(dataLine), &got); err != nil {
		t.Fatalf("data line is not valid JSON-RPC: %v (line=%q)", err, dataLine)
	}
	if got.Error != nil {
		t.Fatalf("error = %+v, want nil", got.Error)
	}
	var result mcpToolsListResult
	if err := json.Unmarshal(got.Result, &result); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if len(result.Tools) != 2 {
		t.Errorf("got %d tools, want 2 (alpha_lookup, beta_search)", len(result.Tools))
	}
}

// TestHandleMCPFederated_SSEFraming_TerminatesWithBlankLine: an SSE reply ends with exactly one "\n\n", or a
// client's event framing breaks.
func TestHandleMCPFederated_SSEFraming_TerminatesWithBlankLine(t *testing.T) {
	cfg := newFederationTestConfig("http://alpha.invalid", "http://beta.invalid", false)
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	req := newFederatedRequest(t, "sk-alice", jsonrpcRequest{JSONRPC: jsonrpcVersion, Method: "ping", ID: json.RawMessage("1")})
	req.Header.Set("Accept", "text/event-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	body := rec.Body.String()
	if !strings.HasSuffix(body, "\n\n") {
		t.Fatalf("body does not end with the SSE blank-line terminator: %q", body)
	}
	if !strings.HasPrefix(body, "data: ") {
		t.Fatalf("body does not start with the \"data: \" field prefix: %q", body)
	}
	// A second terminator would split the reply into two events.
	if n := strings.Count(body, "\n\n"); n != 1 {
		t.Errorf("body contains %d blank-line terminators, want exactly 1: %q", n, body)
	}
}

// TestHandleMCPFederated_ErrorResponses_HonourNegotiatedSSEFraming: a client that asked for SSE gets errors as
// SSE too, or it cannot parse them.
func TestHandleMCPFederated_ErrorResponses_HonourNegotiatedSSEFraming(t *testing.T) {
	t.Run("parse error", func(t *testing.T) {
		cfg := newFederationTestConfig("http://alpha.invalid", "http://beta.invalid", false)
		h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, federatedMCPPath, strings.NewReader("not json"))
		req.Header.Set("Authorization", "Bearer sk-alice")
		req.Header.Set("Accept", "text/event-stream")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("Content-Type = %q, want %q", ct, "text/event-stream")
		}
		dataLine, ok := extractSingleSSEDataLine(t, rec.Body.String())
		if !ok {
			t.Fatalf("body has no parseable \"data:\" line: %q", rec.Body.String())
		}
		var got jsonrpcResponse
		if err := json.Unmarshal([]byte(dataLine), &got); err != nil {
			t.Fatalf("data line is not valid JSON-RPC: %v", err)
		}
		if got.Error == nil || got.Error.Code != jsonrpcParseError {
			t.Errorf("error = %+v, want code %d", got.Error, jsonrpcParseError)
		}
	})

	t.Run("tools/call unknown prefix", func(t *testing.T) {
		cfg := newFederationTestConfig("http://alpha.invalid", "http://beta.invalid", false)
		h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		params, _ := json.Marshal(mcpToolCallParams{Name: "nosuch_tool"})
		req := newFederatedRequest(t, "sk-alice", jsonrpcRequest{JSONRPC: jsonrpcVersion, Method: "tools/call", ID: json.RawMessage("9"), Params: params})
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("Content-Type = %q, want %q", ct, "text/event-stream")
		}
		dataLine, ok := extractSingleSSEDataLine(t, rec.Body.String())
		if !ok {
			t.Fatalf("body has no parseable \"data:\" line: %q", rec.Body.String())
		}
		var got jsonrpcResponse
		if err := json.Unmarshal([]byte(dataLine), &got); err != nil {
			t.Fatalf("data line is not valid JSON-RPC: %v", err)
		}
		if got.Error == nil || got.Error.Code != jsonrpcInvalidParams {
			t.Errorf("error = %+v, want code %d", got.Error, jsonrpcInvalidParams)
		}
	})
}

// TestHandleMCPFederated_Notification_Returns202NoBody_EvenWithAcceptSSE: a notification's 202 is never wrapped
// in an SSE frame.
func TestHandleMCPFederated_Notification_Returns202NoBody_EvenWithAcceptSSE(t *testing.T) {
	cfg := newFederationTestConfig("http://alpha.invalid", "http://beta.invalid", false)
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	req := newFederatedRequest(t, "sk-alice", jsonrpcRequest{JSONRPC: jsonrpcVersion, Method: "notifications/initialized"})
	req.Header.Set("Accept", "text/event-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202, body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("body = %q, want empty — a notification must never be wrapped in an SSE frame", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct == "text/event-stream" {
		t.Errorf("Content-Type = %q, must not be set to text/event-stream for a bodyless 202", ct)
	}
}

// extractSingleSSEDataLine returns the payload of the "data:" line through lastSSEDataLine, the production
// parser.
func extractSingleSSEDataLine(t *testing.T, body string) (string, bool) {
	t.Helper()
	data := lastSSEDataLine([]byte(body))
	if len(data) == 0 || string(data) == body {
		return "", false
	}
	return string(data), true
}

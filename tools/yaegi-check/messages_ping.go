// This file probes the /v1/messages stream pings under Yaegi: a timer goroutine writes them beside the
// adapter. Yaegi drops http.Flusher, so only their place in the finished reply can be checked.
package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/traefik/yaegi/interp"
)

const mpStall = 150 * time.Millisecond

func exerciseMessagesPing(i *interp.Interpreter, pkgName string) error {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(mpStall)
		_, _ = io.WriteString(w, "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer up.Close()

	for interval, wantPing := range map[string]bool{"20ms": true, "0": false} {
		cfg := `{"providers":{"mp":{"type":"openai","baseUrl":"` + up.URL + `","apiKey":"sk-up","models":["m"]}},` +
			`"messages":{"pingInterval":"` + interval + `"},"groups":{"g":{}},"users":{"inline":[{"name":"mf","group":"g","apiKey":"` + mfKey + `"}]}}`
		handler, err := newRouterV2Handler(i, pkgName, cfg)
		if err != nil {
			return err
		}
		body := mfMessages(handler, `{"model":"mp/m","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"u"}]}`).Body.String()
		start, ping, stop := strings.Index(body, "event: message_start"), strings.Index(body, "event: ping"), strings.Index(body, "event: message_stop")
		if start < 0 || stop < 0 || (wantPing && (ping < start || ping > stop)) || (!wantPing && ping >= 0) {
			return fmt.Errorf("messages pingInterval %q: body=%q, want pings between start and stop: %v", interval, body, wantPing)
		}
	}
	fmt.Println("yaegi-check: a silent translated stream got pings and pingInterval 0 gave none under the interpreter")
	return nil
}

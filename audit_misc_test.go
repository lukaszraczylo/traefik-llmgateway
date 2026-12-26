package traefikllmgateway

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAudit_MultipartPartDisposition(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"ok"}`))
	}))
	defer srv.Close()
	gw := newMediaTestGateway(t, newMediaTestConfig(srv.URL, "cheap"))

	const cd = "Content-Disposition: "
	tests := []struct {
		name, headers string
		status        int
	}{
		{"attachment", cd + `attachment; name="model"`, http.StatusBadRequest},
		{"two headers", cd + "form-data; name=\"x\"\r\n" + cd + `form-data; name="model"`, http.StatusBadRequest},
		{"name star", cd + `form-data; name="model"; name*=utf-8''x`, http.StatusBadRequest},
		{"name star on another part", cd + `form-data; name="extra"; name*=utf-8''model`, http.StatusBadRequest},
		{"name star continuation", cd + `form-data; name="x"; NAME*0=mod; name*1=el`, http.StatusBadRequest},
		{"no header", "Content-Type: text/plain", http.StatusBadRequest},
		{"empty name", cd + `form-data; name=""`, http.StatusBadRequest},
		{"unparseable", cd + `form-data; name="a"; name="model"`, http.StatusBadRequest},
		{"filename star", cd + `form-data; name="extra"; filename*=utf-8''a%20b.wav`, http.StatusOK},
		{"quoted name star text", cd + `form-data; name="extra"; filename="a; name*=b.wav"`, http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got = nil
			body := "--B\r\n" + cd + "form-data; name=\"model\"\r\n\r\ncheap\r\n" +
				"--B\r\n" + tc.headers + "\r\n\r\nexpensive\r\n--B--\r\n"
			req := httptest.NewRequest(http.MethodPost, audioTranscriptionsPath, bytes.NewReader([]byte(body)))
			req.Header.Set("Content-Type", "multipart/form-data; boundary=B")
			req.Header.Set("Authorization", "Bearer sk-alice")
			rec := httptest.NewRecorder()
			gw.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == http.StatusOK {
				assert.Equal(t, body, string(got), "the body must be replayed byte for byte")
			} else {
				assert.Nil(t, got, "a refused body must not reach the upstream")
			}
		})
	}
}

package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRouter(t *testing.T) {
	makeBackend := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"backend": name,
				"path":    r.URL.Path,
				"body":    string(body),
				"auth":    r.Header.Get("Authorization"),
				"xapikey": r.Header.Get("x-api-key"),
			})
		}))
	}

	big := makeBackend("big")
	defer big.Close()
	small := makeBackend("small")
	defer small.Close()
	external := makeBackend("external")
	defer external.Close()

	rt, err := NewRouter(&Config{
		Listen:  ":0",
		Default: big.URL,
		Routes: map[string]RouteConfig{
			"external":    {URL: external.URL + "/v1", APIKey: "secret-key"},
			"llama-big":   {URL: big.URL},
			"llama-small": {URL: small.URL},
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	tests := []struct {
		name        string
		method      string
		path        string
		body        string
		wantBackend string
		wantAuth    string
		wantXAPIKey string
	}{
		{"external with key & dedup /v1", http.MethodPost, "/v1/messages", `{"model":"external","stream":true}`, "external", "Bearer secret-key", "secret-key"},
		{"opus/sonnet -> big", http.MethodPost, "/v1/messages", `{"model":"llama-big","stream":true,"messages":[]}`, "big", "", ""},
		{"haiku -> small", http.MethodPost, "/v1/messages", `{"model":"llama-small","stream":true,"messages":[]}`, "small", "", ""},
		{"case-insensitive -> small", http.MethodPost, "/v1/messages", `{"model":"LLAMA-SMALL"}`, "small", "", ""},
		{"unknown model -> default", http.MethodPost, "/v1/messages", `{"model":"other"}`, "big", "", ""},
		{"get health -> default", http.MethodGet, "/health", "", "big", "", ""},
		{"invalid json -> default", http.MethodPost, "/v1/messages", `{not-json`, "big", "", ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			rt.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, quer 200 (body=%s)", rec.Code, rec.Body.String())
			}
			var got map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("unmarshal resposta: %v", err)
			}
			if got["backend"] != tc.wantBackend {
				t.Errorf("backend = %q, quer %q", got["backend"], tc.wantBackend)
			}
			if got["path"] != tc.path {
				t.Errorf("path = %q, quer %q", got["path"], tc.path)
			}
			if got["body"] != tc.body {
				t.Errorf("body alterado: got %q, quer %q", got["body"], tc.body)
			}
			if got["auth"] != tc.wantAuth {
				t.Errorf("Authorization = %q, quer %q", got["auth"], tc.wantAuth)
			}
			if got["xapikey"] != tc.wantXAPIKey {
				t.Errorf("x-api-key = %q, quer %q", got["xapikey"], tc.wantXAPIKey)
			}
		})
	}
}

func TestStreamMetrics(t *testing.T) {
	start := time.Now()
	m := &streamMetrics{start: start, status: http.StatusOK, isSSE: true}
	chunks := []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":120}}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"oi\"}}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":50}}\n\n",
	}
	for i, c := range chunks {
		if i == 1 {
			time.Sleep(15 * time.Millisecond)
		}
		m.observe([]byte(c))
	}
	m.finalize()

	if m.inputTokens != 120 {
		t.Fatalf("inputTokens = %d, quer 120", m.inputTokens)
	}
	if m.outputTokens != 50 {
		t.Fatalf("outputTokens = %d, quer 50", m.outputTokens)
	}
	sum := m.summary(m.firstToken.Add(1 * time.Second))
	if !strings.Contains(sum, "50.0 t/s") {
		t.Fatalf("summary = %q, esperado conter '50.0 t/s'", sum)
	}
}

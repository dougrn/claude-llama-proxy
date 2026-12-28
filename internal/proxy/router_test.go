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

func TestAutoRouting(t *testing.T) {
	makeBackend := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(body, &payload)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"backend": name,
				"model":   payload.Model,
			})
		}))
	}

	big := makeBackend("big")
	defer big.Close()
	small := makeBackend("small")
	defer small.Close()

	rt, err := NewRouter(&Config{
		Listen:  ":0",
		Default: big.URL,
		Routes: map[string]RouteConfig{
			"llama-big":   {URL: big.URL},
			"llama-small": {URL: small.URL},
		},
		Auto: &AutoConfig{
			Alias:            "auto",
			Small:            "llama-small",
			Large:            "llama-big",
			MaxSmallBytes:    300,
			MaxSmallMessages: 2,
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	send := func(body string) (string, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, quer 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var got map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return got["backend"], got["model"]
	}

	// 1. Prompt simples sem tools -> small + model reescrito
	if b, m := send(`{"model":"auto","messages":[{"role":"user","content":"resuma em 1 linha"}]}`); b != "small" || m != "llama-small" {
		t.Errorf("simples: got (%s, %s), quer (small, llama-small)", b, m)
	}

	// 2. Com tools -> large + afinidade de sessão
	if b, m := send(`{"model":"auto","system":"sys1","tools":[{"name":"bash"}],"messages":[{"role":"user","content":"oi"}]}`); b != "big" || m != "llama-big" {
		t.Errorf("tools: got (%s, %s), quer (big, llama-big)", b, m)
	}

	// 3. Mesmo system + primeira mensagem sem tools -> mantém afinidade em large
	if b, m := send(`{"model":"auto","system":"sys1","messages":[{"role":"user","content":"oi"}]}`); b != "big" || m != "llama-big" {
		t.Errorf("afinidade: got (%s, %s), quer (big, llama-big)", b, m)
	}

	// 4. Thinking habilitado -> large
	if b, m := send(`{"model":"auto","thinking":{"type":"enabled"},"messages":[{"role":"user","content":"oi"}]}`); b != "big" || m != "llama-big" {
		t.Errorf("thinking: got (%s, %s), quer (big, llama-big)", b, m)
	}

	// 5. Mais mensagens que max_small_messages -> large
	if b, m := send(`{"model":"auto","messages":[{"role":"user","content":"1"},{"role":"assistant","content":"2"},{"role":"user","content":"3"}]}`); b != "big" || m != "llama-big" {
		t.Errorf("messages_count: got (%s, %s), quer (big, llama-big)", b, m)
	}

	// 6. Body maior que max_small_bytes -> large
	longText := strings.Repeat("a", 320)
	if b, m := send(`{"model":"auto","messages":[{"role":"user","content":"` + longText + `"}]}`); b != "big" || m != "llama-big" {
		t.Errorf("body_size: got (%s, %s), quer (big, llama-big)", b, m)
	}

	// 7. Rota explícita continua sem alteração
	if b, m := send(`{"model":"llama-small","tools":[{"name":"bash"}],"messages":[{"role":"user","content":"oi"}]}`); b != "small" || m != "llama-small" {
		t.Errorf("explicita: got (%s, %s), quer (small, llama-small)", b, m)
	}
}

func TestAutoRoutingToolOffload(t *testing.T) {
	makeBackend := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(body, &payload)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"backend": name,
				"model":   payload.Model,
			})
		}))
	}

	big := makeBackend("big")
	defer big.Close()
	small := makeBackend("small")
	defer small.Close()

	affinityOff := false
	rt, err := NewRouter(&Config{
		Listen:  ":0",
		Default: big.URL,
		Routes: map[string]RouteConfig{
			"llama-big":   {URL: big.URL},
			"llama-small": {URL: small.URL},
		},
		Auto: &AutoConfig{
			Alias:              "auto",
			Small:              "llama-small",
			Large:              "llama-big",
			MaxSmallBytes:      1024,
			MaxSmallMessages:   2,
			SessionAffinity:    &affinityOff,
			AllowTools:         true,
			ToolResultsToSmall: true,
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	send := func(body string) (string, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, quer 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var got map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return got["backend"], got["model"]
	}

	// 1. allow_tools: true -> tools sozinho não força large
	if b, m := send(`{"model":"auto","tools":[{"name":"bash"}],"messages":[{"role":"user","content":"liste arquivos"}]}`); b != "small" || m != "llama-small" {
		t.Errorf("allow_tools: got (%s, %s), quer (small, llama-small)", b, m)
	}

	// 2. tool_result na última mensagem -> small mesmo acima de max_small_messages
	if b, m := send(`{"model":"auto","tools":[{"name":"bash"}],"messages":[{"role":"user","content":"1"},{"role":"assistant","content":"2"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"ok"}]}]}`); b != "small" || m != "llama-small" {
		t.Errorf("tool_result: got (%s, %s), quer (small, llama-small)", b, m)
	}

	// 3. thinking continua indo para large
	if b, m := send(`{"model":"auto","thinking":{"type":"enabled"},"tools":[{"name":"bash"}],"messages":[{"role":"user","content":"planeje"}]}`); b != "big" || m != "llama-big" {
		t.Errorf("thinking: got (%s, %s), quer (big, llama-big)", b, m)
	}

	// 4. sem tool_result e acima de max_small_messages -> large
	if b, m := send(`{"model":"auto","tools":[{"name":"bash"}],"messages":[{"role":"user","content":"1"},{"role":"assistant","content":"2"},{"role":"user","content":"3"}]}`); b != "big" || m != "llama-big" {
		t.Errorf("messages_count: got (%s, %s), quer (big, llama-big)", b, m)
	}
}

func TestAutoRoutingThreeTiers(t *testing.T) {
	makeBackend := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(body, &payload)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"backend": name,
				"model":   payload.Model,
			})
		}))
	}

	small := makeBackend("small")
	defer small.Close()
	medium := makeBackend("medium")
	defer medium.Close()
	large := makeBackend("large")
	defer large.Close()

	affinityOff := false
	rt, err := NewRouter(&Config{
		Listen:  ":0",
		Default: medium.URL,
		Routes: map[string]RouteConfig{
			"llama-small": {URL: small.URL},
			"llama-med":   {URL: medium.URL},
			"iafree":      {URL: large.URL},
		},
		Auto: &AutoConfig{
			Alias:              "auto",
			Small:              "llama-small",
			Medium:             "llama-med",
			Large:              "iafree",
			MaxSmallBytes:      1024,
			MaxSmallMessages:   2,
			MaxMediumBytes:     1024,
			MaxMediumMessages:  4,
			SessionAffinity:    &affinityOff,
			AllowTools:         true,
			AllowThinking:      true,
			ToolResultsToSmall: true,
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	send := func(body string) (string, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, quer 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var got map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return got["backend"], got["model"]
	}

	// 1. 1 msg com tools + thinking -> small
	if b, m := send(`{"model":"auto","thinking":{"type":"enabled"},"tools":[{"name":"bash"}],"messages":[{"role":"user","content":"oi"}]}`); b != "small" || m != "llama-small" {
		t.Errorf("tier small: got (%s, %s), quer (small, llama-small)", b, m)
	}

	// 2. 3 msgs (acima de max_small_messages=2, até max_medium_messages=4) -> medium
	if b, m := send(`{"model":"auto","thinking":{"type":"enabled"},"tools":[{"name":"bash"}],"messages":[{"role":"user","content":"1"},{"role":"assistant","content":"2"},{"role":"user","content":"3"}]}`); b != "medium" || m != "llama-med" {
		t.Errorf("tier medium: got (%s, %s), quer (medium, llama-med)", b, m)
	}

	// 3. 5 msgs (acima de max_medium_messages=4) -> large (iafree)
	if b, m := send(`{"model":"auto","thinking":{"type":"enabled"},"tools":[{"name":"bash"}],"messages":[{"role":"user","content":"1"},{"role":"assistant","content":"2"},{"role":"user","content":"3"},{"role":"assistant","content":"4"},{"role":"user","content":"5"}]}`); b != "large" || m != "iafree" {
		t.Errorf("tier large: got (%s, %s), quer (large, iafree)", b, m)
	}

	// 4. 5 msgs mas última é tool_result -> small
	if b, m := send(`{"model":"auto","thinking":{"type":"enabled"},"tools":[{"name":"bash"}],"messages":[{"role":"user","content":"1"},{"role":"assistant","content":"2"},{"role":"user","content":"3"},{"role":"assistant","content":"4"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"ok"}]}]}`); b != "small" || m != "llama-small" {
		t.Errorf("tool_result 3 tiers: got (%s, %s), quer (small, llama-small)", b, m)
	}
}

func TestAutoTaskRouting(t *testing.T) {
	makeBackend := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"backend": name})
		}))
	}

	small := makeBackend("small")
	defer small.Close()
	medium := makeBackend("medium")
	defer medium.Close()
	large := makeBackend("large")
	defer large.Close()

	affinityOff := false
	rt, err := NewRouter(&Config{
		Listen:  ":0",
		Default: medium.URL,
		Routes: map[string]RouteConfig{
			"llama-small": {URL: small.URL},
			"llama-med":   {URL: medium.URL},
			"iafree":      {URL: large.URL},
		},
		Auto: &AutoConfig{
			Alias:              "auto",
			Small:              "llama-small",
			Medium:             "llama-med",
			Large:              "iafree",
			MaxSmallBytes:      1572864,
			MaxSmallMessages:   10,
			MaxMediumBytes:     1572864,
			MaxMediumMessages:  24,
			SessionAffinity:    &affinityOff,
			AllowTools:         true,
			AllowThinking:      true,
			ToolResultsToSmall: true,
			TaskRouting:        true,
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	send := func(body string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, quer 200", rec.Code)
		}
		var got map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		return got["backend"]
	}

	// Tarefa trivial -> small
	if got := send(`{"model":"auto","tools":[{"name":"bash"}],"thinking":{"type":"enabled"},"messages":[{"role":"user","content":"gera uma mensagem de commit curta"}]}`); got != "small" {
		t.Errorf("trivial: got %q, quer small", got)
	}

	// Tarefa normal de código -> medium
	if got := send(`{"model":"auto","tools":[{"name":"bash"}],"thinking":{"type":"enabled"},"messages":[{"role":"user","content":"adiciona um campo email na struct User e ajusta o teste unitário correspondente no pacote"}]}`); got != "medium" {
		t.Errorf("medium: got %q, quer medium", got)
	}

	// Tarefa arquitetural/pesada mesmo no turno 1 -> large (iafree)
	if got := send(`{"model":"auto","tools":[{"name":"bash"}],"thinking":{"type":"enabled"},"messages":[{"role":"user","content":"refatora a arquitetura de autenticação para OAuth2 e investiga a race condition"}]}`); got != "large" {
		t.Errorf("hard: got %q, quer large", got)
	}

	// Spec longa colada -> large
	longPrompt := strings.Repeat("requisito detalhado do sistema ", 50)
	if got := send(`{"model":"auto","messages":[{"role":"user","content":"` + longPrompt + `"}]}`); got != "large" {
		t.Errorf("long prompt: got %q, quer large", got)
	}

	// tool_result -> small
	if got := send(`{"model":"auto","tools":[{"name":"bash"}],"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"ok"}]}]}`); got != "small" {
		t.Errorf("tool_result: got %q, quer small", got)
	}

	// <system-reminder> grande com keywords pesadas não deve inflar o score para large
	reminder := "<system-reminder>" + strings.Repeat("security architecture refactor design ", 40) + "</system-reminder>"
	if got := send(`{"model":"auto","messages":[{"role":"user","content":[{"type":"text","text":"` + reminder + `"},{"type":"text","text":"ok continua"}]}]}`); got != "small" {
		t.Errorf("system-reminder stripped: got %q, quer small", got)
	}
}

func TestAutoMediumBusyOverflow(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})

	medium := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"backend": "medium"})
	}))
	defer medium.Close()

	small := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"backend": "small"})
	}))
	defer small.Close()

	large := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"backend": "large"})
	}))
	defer large.Close()

	affinityOff := false
	rt, err := NewRouter(&Config{
		Listen:  ":0",
		Default: medium.URL,
		Routes: map[string]RouteConfig{
			"llama-small": {URL: small.URL},
			"llama-med":   {URL: medium.URL},
			"iafree":      {URL: large.URL},
		},
		Auto: &AutoConfig{
			Alias:               "auto",
			Small:               "llama-small",
			Medium:              "llama-med",
			Large:               "iafree",
			MaxSmallBytes:       1572864,
			MaxSmallMessages:    10,
			MaxMediumBytes:      1572864,
			MaxMediumMessages:   24,
			MediumMaxConcurrent: 1,
			MediumOverflow:      "large",
			SessionAffinity:     &affinityOff,
			AllowTools:          true,
			AllowThinking:       true,
			ToolResultsToSmall:  true,
			TaskRouting:         true,
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	body := `{"model":"auto","messages":[{"role":"user","content":"adiciona um campo email na struct User e ajusta o teste unitário"}]}`
	firstDone := make(chan string, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		var got map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		firstDone <- got["backend"]
	}()

	<-entered

	// Segunda requisição normal enquanto medium (1 slot) está ocupado -> transborda para large
	req2 := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	rt.ServeHTTP(rec2, req2)
	var got2 map[string]string
	_ = json.Unmarshal(rec2.Body.Bytes(), &got2)
	if got2["backend"] != "large" {
		t.Errorf("overflow: got %q, quer large", got2["backend"])
	}

	close(release)
	if got1 := <-firstDone; got1 != "medium" {
		t.Errorf("first: got %q, quer medium", got1)
	}
}

func TestRouteRetryAndFallbackTimeout(t *testing.T) {
	var primaryCalls int
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls++
		time.Sleep(1500 * time.Millisecond) // excede timeout_seconds=1
		w.WriteHeader(http.StatusOK)
	}))
	defer primary.Close()

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &payload)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"backend": "fallback",
			"model":   payload.Model,
		})
	}))
	defer fallback.Close()

	rt, err := NewRouter(&Config{
		Listen:  ":0",
		Default: fallback.URL,
		Routes: map[string]RouteConfig{
			"iafree": {
				URL:            primary.URL,
				TimeoutSeconds: 1,
				MaxRetries:     3,
				Fallback:       "llama.cpp",
			},
			"llama.cpp": {URL: fallback.URL},
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"iafree","messages":[{"role":"user","content":"oi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, quer 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if primaryCalls != 3 {
		t.Errorf("primaryCalls = %d, quer 3", primaryCalls)
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["backend"] != "fallback" || got["model"] != "llama.cpp" {
		t.Errorf("got (%q, %q), quer (fallback, llama.cpp)", got["backend"], got["model"])
	}
}

func TestAutoLLMClassifier(t *testing.T) {
	var nextLabel string
	small := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		if !req.Stream {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": []map[string]string{{"type": "text", "text": nextLabel}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"backend": "small"})
	}))
	defer small.Close()

	medium := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"backend": "medium"})
	}))
	defer medium.Close()

	large := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"backend": "large"})
	}))
	defer large.Close()

	affinityOff := false
	rt, err := NewRouter(&Config{
		Listen:  ":0",
		Default: medium.URL,
		Routes: map[string]RouteConfig{
			"llama-small": {URL: small.URL},
			"llama-med":   {URL: medium.URL},
			"iafree":      {URL: large.URL},
		},
		Auto: &AutoConfig{
			Alias:                    "auto",
			Small:                    "llama-small",
			Medium:                   "llama-med",
			Large:                    "iafree",
			MaxSmallBytes:            1572864,
			MaxSmallMessages:         10,
			MaxMediumBytes:           1572864,
			MaxMediumMessages:        24,
			SessionAffinity:          &affinityOff,
			AllowTools:               true,
			AllowThinking:            true,
			ToolResultsToSmall:       true,
			TaskRouting:              true,
			LLMClassifier:            true,
			ClassifierTimeoutSeconds: 2,
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	send := func(prompt string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"auto","stream":true,"messages":[{"role":"user","content":"`+prompt+`"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		var got map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		return got["backend"]
	}

	nextLabel = "SMALL"
	if got := send("gera commit curto"); got != "small" {
		t.Errorf("SMALL: got %q, quer small", got)
	}
	nextLabel = "MEDIUM"
	if got := send("implementa endpoint rest de usuarios"); got != "medium" {
		t.Errorf("MEDIUM: got %q, quer medium", got)
	}
	nextLabel = "LARGE"
	if got := send("redesinha arquitetura distribuida com oauth"); got != "large" {
		t.Errorf("LARGE: got %q, quer large", got)
	}
}

func TestAutoLLMClassifierCache(t *testing.T) {
	var classifierCalls int
	small := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		if !req.Stream {
			classifierCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": []map[string]string{{"type": "text", "text": "MEDIUM"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"backend": "small"})
	}))
	defer small.Close()

	medium := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"backend": "medium"})
	}))
	defer medium.Close()

	large := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"backend": "large"})
	}))
	defer large.Close()

	affinityOff := false
	rt, err := NewRouter(&Config{
		Listen:  ":0",
		Default: medium.URL,
		Routes: map[string]RouteConfig{
			"llama-small": {URL: small.URL},
			"llama-med":   {URL: medium.URL},
			"iafree":      {URL: large.URL},
		},
		Auto: &AutoConfig{
			Alias:                    "auto",
			Small:                    "llama-small",
			Medium:                   "llama-med",
			Large:                    "iafree",
			MaxSmallBytes:            1572864,
			MaxSmallMessages:         10,
			MaxMediumBytes:           1572864,
			MaxMediumMessages:        24,
			SessionAffinity:          &affinityOff,
			AllowTools:               true,
			AllowThinking:            true,
			ToolResultsToSmall:       true,
			TaskRouting:              true,
			LLMClassifier:            true,
			ClassifierTimeoutSeconds: 2,
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	send := func(prompt string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"auto","stream":true,"messages":[{"role":"user","content":"`+prompt+`"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		var got map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		return got["backend"]
	}

	// 1. Primeira chamada -> consulta o classificador 9B
	if got := send("adiciona campo email na struct user do projeto"); got != "medium" {
		t.Fatalf("1st: got %q, quer medium", got)
	}
	// 2. Repetida (case/pontuação diferente) -> cache exato (llm_cache:medium)
	if got := send("Adiciona campo email na struct user do projeto!"); got != "medium" {
		t.Fatalf("2nd exact: got %q, quer medium", got)
	}
	// 3. Semelhante (Jaccard >= 0.75) -> cache por similaridade (llm_sim:medium)
	if got := send("adiciona campo telefone na struct user do projeto"); got != "medium" {
		t.Fatalf("3rd sim: got %q, quer medium", got)
	}

	if classifierCalls != 1 {
		t.Errorf("classifierCalls = %d, quer 1 (cache exato + similaridade)", classifierCalls)
	}
}

func TestRouteThinkingCapability(t *testing.T) {
	makeBackend := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"backend": name,
				"body":    string(body),
			})
		}))
	}

	small := makeBackend("small")
	defer small.Close()
	medium := makeBackend("medium")
	defer medium.Close()
	noThink := makeBackend("iafree")
	defer noThink.Close()

	thinkFalse := false
	thinkTrue := true
	affinityOff := false
	rt, err := NewRouter(&Config{
		Listen:  ":0",
		Default: medium.URL,
		Routes: map[string]RouteConfig{
			"llama-small": {URL: small.URL, Thinking: &thinkTrue},
			"llama-med":   {URL: medium.URL, Thinking: &thinkTrue},
			"iafree":      {URL: noThink.URL, Thinking: &thinkFalse},
		},
		Auto: &AutoConfig{
			Alias:              "auto",
			Small:              "llama-small",
			Medium:             "llama-med",
			Large:              "iafree",
			MaxSmallBytes:      1572864,
			MaxSmallMessages:   10,
			MaxMediumBytes:     1572864,
			MaxMediumMessages:  24,
			SessionAffinity:    &affinityOff,
			AllowTools:         true,
			AllowThinking:      true,
			ToolResultsToSmall: true,
			TaskRouting:        true,
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	send := func(body string) (string, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		var got map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		return got["backend"], got["body"]
	}

	// 1. Tarefa pesada COM thinking -> iafree não suporta, roteia para medium (llama-med)
	if b, _ := send(`{"model":"auto","thinking":{"type":"enabled"},"messages":[{"role":"user","content":"refatora a arquitetura de autenticação"}]}`); b != "medium" {
		t.Errorf("hard with thinking: got %q, quer medium", b)
	}

	// 2. Tarefa pesada SEM thinking -> vai para iafree normalmente
	if b, _ := send(`{"model":"auto","messages":[{"role":"user","content":"refatora a arquitetura de autenticação"}]}`); b != "iafree" {
		t.Errorf("hard without thinking: got %q, quer iafree", b)
	}

	// 3. Chamada direta para iafree COM thinking -> remove o campo thinking antes de encaminhar
	if b, outBody := send(`{"model":"iafree","thinking":{"type":"enabled"},"messages":[{"role":"user","content":"oi"}]}`); b != "iafree" || strings.Contains(outBody, `"thinking"`) {
		t.Errorf("direct no-think strip: backend=%q body=%s", b, outBody)
	}
}

func TestAutoLoopEscalation(t *testing.T) {
	makeBackend := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"backend": name})
		}))
	}

	small := makeBackend("small")
	defer small.Close()
	medium := makeBackend("medium")
	defer medium.Close()
	large := makeBackend("large")
	defer large.Close()

	affinityOff := false
	rt, err := NewRouter(&Config{
		Listen:  ":0",
		Default: medium.URL,
		Routes: map[string]RouteConfig{
			"llama-small": {URL: small.URL},
			"llama-med":   {URL: medium.URL},
			"iafree":      {URL: large.URL},
		},
		Auto: &AutoConfig{
			Alias:              "auto",
			Small:              "llama-small",
			Medium:             "llama-med",
			Large:              "iafree",
			MaxSmallBytes:      1572864,
			MaxSmallMessages:   10,
			MaxMediumBytes:     1572864,
			MaxMediumMessages:  24,
			SessionAffinity:    &affinityOff,
			AllowTools:         true,
			AllowThinking:      true,
			ToolResultsToSmall: true,
			TaskRouting:        true,
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	send := func(body string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		var got map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		return got["backend"]
	}

	// 1. Chamada tool_use idêntica repetida -> escala para medium (loop:same_tool)
	sameTool := `{"model":"auto","tools":[{"name":"bash"}],"messages":[
		{"role":"user","content":"corrige"},
		{"role":"assistant","content":[{"type":"tool_use","name":"bash","input":{"cmd":"go test"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"ok"}]},
		{"role":"assistant","content":[{"type":"tool_use","name":"bash","input":{"cmd":"go test"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"2","content":"ok"}]}
	]}`
	if got := send(sameTool); got != "medium" {
		t.Errorf("same_tool: got %q, quer medium", got)
	}

	// 2. 2 tool_results seguidos com is_error=true -> escala para medium (loop:tool_errors)
	toolErrors := `{"model":"auto","tools":[{"name":"bash"}],"messages":[
		{"role":"user","content":"corrige"},
		{"role":"assistant","content":[{"type":"tool_use","name":"bash","input":{"cmd":"a"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"fail","is_error":true}]},
		{"role":"assistant","content":[{"type":"tool_use","name":"bash","input":{"cmd":"b"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"2","content":"fail","is_error":true}]}
	]}`
	if got := send(toolErrors); got != "medium" {
		t.Errorf("tool_errors: got %q, quer medium", got)
	}

	// 3. 4 turnos consecutivos com chamadas DIFERENTES não é loop -> mantém em small
	manySteps := `{"model":"auto","tools":[{"name":"bash"}],"messages":[
		{"role":"user","content":"corrige"},
		{"role":"assistant","content":[{"type":"tool_use","name":"read","input":{"f":"1"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"ok"}]},
		{"role":"assistant","content":[{"type":"tool_use","name":"read","input":{"f":"2"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"2","content":"ok"}]},
		{"role":"assistant","content":[{"type":"tool_use","name":"read","input":{"f":"3"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"3","content":"ok"}]},
		{"role":"assistant","content":[{"type":"tool_use","name":"read","input":{"f":"4"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"4","content":"ok"}]}
	]}`
	if got := send(manySteps); got != "small" {
		t.Errorf("different steps should not trigger loop: got %q, quer small", got)
	}

	// 4. Formato OpenAI (/v1/chat/completions): tool_calls idênticos repetidos -> escala para medium
	openaiSameTool := `{"model":"auto","messages":[
		{"role":"user","content":"continue"},
		{"role":"assistant","tool_calls":[{"id":"1","type":"function","function":{"name":"search_web","arguments":"{\"query\":\"Coursera Course 3\"}"}}]},
		{"role":"tool","tool_call_id":"1","content":"resultado"},
		{"role":"assistant","tool_calls":[{"id":"2","type":"function","function":{"name":"search_web","arguments":"{\"query\":\"Coursera Course 3\"}"}}]},
		{"role":"tool","tool_call_id":"2","content":"resultado"}
	]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(openaiSameTool))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, req)
	var gotOA map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &gotOA)
	if gotOA["backend"] != "medium" {
		t.Errorf("openai same_tool: got %q, quer medium", gotOA["backend"])
	}
}

func TestRouteFallbackChain(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1500 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer first.Close()

	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1500 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer second.Close()

	third := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &payload)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"backend": "third",
			"model":   payload.Model,
		})
	}))
	defer third.Close()

	rt, err := NewRouter(&Config{
		Listen:  ":0",
		Default: second.URL,
		Routes: map[string]RouteConfig{
			"iafree":          {URL: first.URL, TimeoutSeconds: 1, MaxRetries: 1, Fallback: "llama.cpp"},
			"llama.cpp":       {URL: second.URL, TimeoutSeconds: 1, MaxRetries: 1, Fallback: "llama-small.cpp"},
			"llama-small.cpp": {URL: third.URL, TimeoutSeconds: 1, MaxRetries: 1, Fallback: "iafree"},
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"iafree","messages":[{"role":"user","content":"oi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, quer 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var got map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got["backend"] != "third" || got["model"] != "llama-small.cpp" {
		t.Errorf("got (%q, %q), quer (third, llama-small.cpp)", got["backend"], got["model"])
	}
}

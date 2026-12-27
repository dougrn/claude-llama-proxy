package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

type routeRetryError struct {
	err error
}

func (e *routeRetryError) Error() string { return e.err.Error() }

type retryErrKey struct{}

type modelPayload struct {
	Model string `json:"model"`
}

type routeEntry struct {
	name       string
	target     *url.URL
	apiKey     string
	proxy      *httputil.ReverseProxy
	active     *atomic.Int64
	timeout    time.Duration
	maxRetries int
	fallback   string
}

type Router struct {
	defaultTarget *url.URL
	defaultProxy  *httputil.ReverseProxy
	routes        map[string]routeEntry
	auto          *autoRouter
	reqSeq        atomic.Uint64
	inFlight      atomic.Int64
}

func newReverseProxy(target *url.URL, apiKey string, respTimeout time.Duration, allowRetry bool) *httputil.ReverseProxy {
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1 // streaming SSE sem buffer
	proxy.Transport = &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: respTimeout, // 0 = sem timeout para prefills longos no llama.cpp
	}
	targetHasV1 := strings.TrimSuffix(target.Path, "/") == "/v1"
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		if targetHasV1 && strings.HasPrefix(req.URL.Path, "/v1/") {
			req.URL.Path = strings.TrimPrefix(req.URL.Path, "/v1")
			if req.URL.RawPath != "" {
				req.URL.RawPath = strings.TrimPrefix(req.URL.RawPath, "/v1")
			}
		}
		origDirector(req)
		req.Host = target.Host
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("x-api-key", apiKey)
		}
	}
	if allowRetry {
		proxy.ModifyResponse = func(resp *http.Response) error {
			if resp.StatusCode >= http.StatusInternalServerError {
				_ = resp.Body.Close()
				return &routeRetryError{err: fmt.Errorf("status %d", resp.StatusCode)}
			}
			return nil
		}
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if allowRetry {
			if slot, ok := r.Context().Value(retryErrKey{}).(*error); ok && slot != nil {
				*slot = err
				return
			}
		}
		log.Printf("erro ao encaminhar %s %s -> %s: %v", r.Method, r.URL.Path, target.String(), err)
		http.Error(w, "bad gateway: "+err.Error(), http.StatusBadGateway)
	}
	return proxy
}

func NewRouter(cfg *Config) (*Router, error) {
	defURL, err := url.Parse(cfg.Default)
	if err != nil || defURL.Scheme == "" || defURL.Host == "" {
		return nil, fmt.Errorf("URL 'default' inválida: %q", cfg.Default)
	}

	rt := &Router{
		defaultTarget: defURL,
		defaultProxy:  newReverseProxy(defURL, "", 0, false),
		routes:        make(map[string]routeEntry, len(cfg.Routes)),
	}

	for model, rc := range cfg.Routes {
		u, err := url.Parse(rc.URL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("URL inválida para modelo %q: %q", model, rc.URL)
		}
		respTimeout := time.Duration(rc.TimeoutSeconds) * time.Second
		if respTimeout < 0 {
			respTimeout = 0
		}
		allowRetry := rc.MaxRetries > 1 || rc.Fallback != "" || respTimeout > 0
		rt.routes[strings.ToLower(strings.TrimSpace(model))] = routeEntry{
			name:       model,
			target:     u,
			apiKey:     rc.APIKey,
			proxy:      newReverseProxy(u, rc.APIKey, respTimeout, allowRetry),
			active:     &atomic.Int64{},
			timeout:    respTimeout,
			maxRetries: rc.MaxRetries,
			fallback:   strings.ToLower(strings.TrimSpace(rc.Fallback)),
		}
	}

	for model, entry := range rt.routes {
		if entry.fallback != "" {
			if _, ok := rt.routes[entry.fallback]; !ok {
				return nil, fmt.Errorf("fallback %q da rota %q não encontrado em 'routes'", entry.fallback, model)
			}
		}
	}

	if cfg.Auto != nil {
		ar := newAutoRouter(cfg.Auto)
		if ar.smallRoute == "" || ar.largeRoute == "" {
			return nil, fmt.Errorf("config 'auto' exige os campos 'small' e 'large'")
		}
		if _, ok := rt.routes[ar.smallRoute]; !ok {
			return nil, fmt.Errorf("rota auto.small %q não encontrada em 'routes'", cfg.Auto.Small)
		}
		if ar.mediumRoute != "" {
			if _, ok := rt.routes[ar.mediumRoute]; !ok {
				return nil, fmt.Errorf("rota auto.medium %q não encontrada em 'routes'", cfg.Auto.Medium)
			}
		}
		if _, ok := rt.routes[ar.largeRoute]; !ok {
			return nil, fmt.Errorf("rota auto.large %q não encontrada em 'routes'", cfg.Auto.Large)
		}
		rt.auto = ar
	}

	return rt, nil
}

func extractModelAndBody(r *http.Request) (string, []byte, error) {
	if r.Body == nil || r.Method == http.MethodGet || r.Method == http.MethodHead {
		return "", nil, nil
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if ct != "" && !strings.Contains(ct, "json") {
		return "", nil, nil
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return "", nil, err
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))

	if len(body) == 0 {
		return "", body, nil
	}
	var payload modelPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", body, nil
	}
	return strings.TrimSpace(payload.Model), body, nil
}

func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	model, body, err := extractModelAndBody(r)
	if err != nil {
		log.Printf("erro ao ler body %s %s: %v", r.Method, r.URL.Path, err)
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	target := rt.defaultTarget
	proxy := rt.defaultProxy
	var selectedEntry *routeEntry
	var forwardBody []byte = body
	label := model
	if rt.auto.matches(model) {
		decision := rt.auto.decide(body)
		if rt.auto.llmClassifier && decision.reason != "tool_result" && decision.reason != "session_large" {
			var p autoInspectPayload
			if json.Unmarshal(body, &p) == nil {
				userText, _ := extractLastUserText(p.Messages)
				if smallEntry, ok := rt.routes[rt.auto.smallRoute]; ok {
					if llmDec, used := rt.auto.classifyWithSmall(r.Context(), smallEntry.target, smallEntry.name, smallEntry.apiKey, userText); used {
						decision = llmDec
					}
				}
			}
		}
		if medEntry, ok := rt.routes[rt.auto.mediumRoute]; ok {
			decision = rt.auto.overflowIfMediumBusy(decision, medEntry.active.Load())
		}
		entry := rt.routes[decision.targetRoute]
		selectedEntry = &entry
		target = entry.target
		proxy = entry.proxy
		forwardBody = rewriteModelField(body, entry.name)
		r.Body = io.NopCloser(bytes.NewReader(forwardBody))
		r.ContentLength = int64(len(forwardBody))
		label = fmt.Sprintf("%s->%s (%s)", model, entry.name, decision.reason)
	} else if model != "" {
		if entry, ok := rt.routes[strings.ToLower(model)]; ok {
			selectedEntry = &entry
			target = entry.target
			proxy = entry.proxy
		}
	}

	if label == "" {
		label = "-"
	}

	id := rt.reqSeq.Add(1)
	active := rt.inFlight.Add(1)
	defer rt.inFlight.Add(-1)
	if selectedEntry != nil && selectedEntry.active != nil {
		selectedEntry.active.Add(1)
		defer selectedEntry.active.Add(-1)
	}

	log.Printf("#%d [START] %s %s model=%s -> %s (ativas: %d)", id, r.Method, r.URL.Path, label, target.Host, active)

	m := &streamMetrics{id: id, modelLabel: label, start: start, status: http.StatusOK}
	mw := &metricsWriter{ResponseWriter: w, m: m}

	if selectedEntry != nil && (selectedEntry.maxRetries > 1 || selectedEntry.fallback != "" || selectedEntry.timeout > 0) {
		attempts := selectedEntry.maxRetries
		if attempts <= 0 {
			attempts = 1
		}
		var lastErr error
		succeeded := false
		for attempt := 1; attempt <= attempts; attempt++ {
			if r.Context().Err() != nil {
				lastErr = r.Context().Err()
				break
			}
			var attemptErr error
			reqCtx := context.WithValue(r.Context(), retryErrKey{}, &attemptErr)
			reqCopy := r.Clone(reqCtx)
			if len(forwardBody) > 0 {
				reqCopy.Body = io.NopCloser(bytes.NewReader(forwardBody))
				reqCopy.ContentLength = int64(len(forwardBody))
			}
			proxy.ServeHTTP(mw, reqCopy)
			if attemptErr == nil {
				succeeded = true
				break
			}
			lastErr = attemptErr
			log.Printf("#%d [RETRY] model=%s tentativa %d/%d falhou (%v)", id, selectedEntry.name, attempt, attempts, attemptErr)
		}
		if !succeeded {
			if selectedEntry.fallback != "" {
				fb := rt.routes[selectedEntry.fallback]
				fbBody := forwardBody
				if len(forwardBody) > 0 {
					fbBody = rewriteModelField(forwardBody, fb.name)
				}
				fbReq := r.Clone(r.Context())
				if len(fbBody) > 0 {
					fbReq.Body = io.NopCloser(bytes.NewReader(fbBody))
					fbReq.ContentLength = int64(len(fbBody))
				}
				log.Printf("#%d [FALLBACK] model=%s -> %s (após %d tentativas)", id, selectedEntry.name, fb.name, attempts)
				label = fmt.Sprintf("%s->%s (fallback)", label, fb.name)
				m.modelLabel = label
				target = fb.target
				if fb.active != nil {
					fb.active.Add(1)
					defer fb.active.Add(-1)
				}
				fb.proxy.ServeHTTP(mw, fbReq)
			} else if lastErr != nil {
				code := http.StatusBadGateway
				if errors.Is(lastErr, context.DeadlineExceeded) || strings.Contains(strings.ToLower(lastErr.Error()), "timeout") {
					code = http.StatusGatewayTimeout
				}
				http.Error(mw, "bad gateway: "+lastErr.Error(), code)
			}
		}
	} else {
		proxy.ServeHTTP(mw, r)
	}
	m.finalize()

	remaining := rt.inFlight.Load() - 1
	log.Printf("#%d [DONE]  %s %s model=%s -> %s | %s (ativas: %d)", id, r.Method, r.URL.Path, label, target.Host, m.summary(time.Now()), remaining)
}

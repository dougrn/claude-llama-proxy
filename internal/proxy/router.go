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
	name             string
	target           *url.URL
	apiKey           string
	proxy            *httputil.ReverseProxy
	active           *atomic.Int64
	timeout          time.Duration
	maxRetries       int
	fallback         string
	supportsThinking bool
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
			name:             model,
			target:           u,
			apiKey:           rc.APIKey,
			proxy:            newReverseProxy(u, rc.APIKey, respTimeout, allowRetry),
			active:           &atomic.Int64{},
			timeout:          respTimeout,
			maxRetries:       rc.MaxRetries,
			fallback:         strings.ToLower(strings.TrimSpace(rc.Fallback)),
			supportsThinking: rc.supportsThinking(),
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
		var p autoInspectPayload
		hasParsed := json.Unmarshal(body, &p) == nil
		reqThinking := hasParsed && hasThinkingEnabled(p.Thinking)

		if rt.auto.llmClassifier && decision.reason != "tool_result" && decision.reason != "session_large" && !strings.HasPrefix(decision.reason, "loop:") && hasParsed {
			userText, _ := extractLastUserText(p.Messages)
			if smallEntry, ok := rt.routes[rt.auto.smallRoute]; ok {
				if llmDec, used := rt.auto.classifyWithSmall(r.Context(), smallEntry.target, smallEntry.name, smallEntry.apiKey, userText); used {
					decision = llmDec
				}
			}
		}
		decision = rt.auto.escalateIfSmallLoop(decision, body)
		if reqThinking {
			if chosen, ok := rt.routes[decision.targetRoute]; ok && !chosen.supportsThinking {
				switch {
				case rt.auto.mediumRoute != "" && rt.routes[rt.auto.mediumRoute].supportsThinking:
					decision = autoDecision{targetRoute: rt.auto.mediumRoute, reason: decision.reason + ":no_thinking"}
				case rt.routes[rt.auto.smallRoute].supportsThinking:
					decision = autoDecision{targetRoute: rt.auto.smallRoute, reason: decision.reason + ":no_thinking"}
				}
			}
		}
		if medEntry, ok := rt.routes[rt.auto.mediumRoute]; ok {
			cand := rt.auto.overflowIfMediumBusy(decision, medEntry.active.Load())
			// Não transborda para uma rota sem thinking se a requisição exige thinking
			if !reqThinking || rt.routes[cand.targetRoute].supportsThinking {
				decision = cand
			}
		}
		entry := rt.routes[decision.targetRoute]
		selectedEntry = &entry
		target = entry.target
		proxy = entry.proxy
		forwardBody = rewriteModelField(body, entry.name)
		if !entry.supportsThinking {
			forwardBody = stripThinkingField(forwardBody)
		}
		r.Body = io.NopCloser(bytes.NewReader(forwardBody))
		r.ContentLength = int64(len(forwardBody))
		label = fmt.Sprintf("%s->%s (%s)", model, entry.name, decision.reason)
	} else if model != "" {
		if entry, ok := rt.routes[strings.ToLower(model)]; ok {
			selectedEntry = &entry
			target = entry.target
			proxy = entry.proxy
			if !entry.supportsThinking && len(body) > 0 {
				forwardBody = stripThinkingField(body)
				r.Body = io.NopCloser(bytes.NewReader(forwardBody))
				r.ContentLength = int64(len(forwardBody))
			}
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
		visited := make(map[string]bool)
		cur := *selectedEntry
		curKey := strings.ToLower(strings.TrimSpace(cur.name))
		curBody := forwardBody
		var lastErr error
		succeeded := false
		isFirstHop := true

		for {
			visited[curKey] = true
			if !isFirstHop {
				if cur.active != nil {
					cur.active.Add(1)
					defer cur.active.Add(-1)
				}
				if len(curBody) > 0 {
					curBody = rewriteModelField(curBody, cur.name)
					if !cur.supportsThinking {
						curBody = stripThinkingField(curBody)
					}
				}
				label = fmt.Sprintf("%s->%s (fallback)", label, cur.name)
				m.modelLabel = label
				target = cur.target
			}

			attempts := cur.maxRetries
			if attempts <= 0 {
				attempts = 1
			}
			for attempt := 1; attempt <= attempts; attempt++ {
				if r.Context().Err() != nil {
					lastErr = r.Context().Err()
					break
				}
				var attemptErr error
				reqCtx := context.WithValue(r.Context(), retryErrKey{}, &attemptErr)
				reqCopy := r.Clone(reqCtx)
				if len(curBody) > 0 {
					reqCopy.Body = io.NopCloser(bytes.NewReader(curBody))
					reqCopy.ContentLength = int64(len(curBody))
				}
				cur.proxy.ServeHTTP(mw, reqCopy)
				if attemptErr == nil {
					succeeded = true
					break
				}
				lastErr = attemptErr
				log.Printf("#%d [RETRY] model=%s tentativa %d/%d falhou (%v)", id, cur.name, attempt, attempts, attemptErr)
			}
			if succeeded || r.Context().Err() != nil {
				break
			}
			if cur.fallback == "" || visited[cur.fallback] {
				break
			}
			next, ok := rt.routes[cur.fallback]
			if !ok {
				break
			}
			log.Printf("#%d [FALLBACK] model=%s -> %s (após %d tentativas)", id, cur.name, next.name, attempts)
			cur = next
			curKey = strings.ToLower(strings.TrimSpace(cur.name))
			isFirstHop = false
		}

		if !succeeded && lastErr != nil {
			code := http.StatusBadGateway
			if errors.Is(lastErr, context.DeadlineExceeded) || strings.Contains(strings.ToLower(lastErr.Error()), "timeout") {
				code = http.StatusGatewayTimeout
			}
			http.Error(mw, "bad gateway: "+lastErr.Error(), code)
		}
	} else {
		proxy.ServeHTTP(mw, r)
	}
	m.finalize()

	remaining := rt.inFlight.Load() - 1
	log.Printf("#%d [DONE]  %s %s model=%s -> %s | %s (ativas: %d)", id, r.Method, r.URL.Path, label, target.Host, m.summary(time.Now()), remaining)
}

package proxy

import (
	"bytes"
	"encoding/json"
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

type modelPayload struct {
	Model string `json:"model"`
}

type routeEntry struct {
	name   string
	target *url.URL
	proxy  *httputil.ReverseProxy
}

type Router struct {
	defaultTarget *url.URL
	defaultProxy  *httputil.ReverseProxy
	routes        map[string]routeEntry
	auto          *autoRouter
	reqSeq        atomic.Uint64
	inFlight      atomic.Int64
}

func newReverseProxy(target *url.URL, apiKey string) *httputil.ReverseProxy {
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1 // streaming SSE sem buffer
	proxy.Transport = &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0, // sem timeout para prefills longos no llama.cpp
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
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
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
		defaultProxy:  newReverseProxy(defURL, ""),
		routes:        make(map[string]routeEntry, len(cfg.Routes)),
	}

	for model, rc := range cfg.Routes {
		u, err := url.Parse(rc.URL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("URL inválida para modelo %q: %q", model, rc.URL)
		}
		rt.routes[strings.ToLower(strings.TrimSpace(model))] = routeEntry{
			name:   model,
			target: u,
			proxy:  newReverseProxy(u, rc.APIKey),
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
	label := model
	if rt.auto.matches(model) {
		decision := rt.auto.decide(body)
		entry := rt.routes[decision.targetRoute]
		target = entry.target
		proxy = entry.proxy
		rewritten := rewriteModelField(body, entry.name)
		r.Body = io.NopCloser(bytes.NewReader(rewritten))
		r.ContentLength = int64(len(rewritten))
		label = fmt.Sprintf("%s->%s (%s)", model, entry.name, decision.reason)
	} else if model != "" {
		if entry, ok := rt.routes[strings.ToLower(model)]; ok {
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

	log.Printf("#%d [START] %s %s model=%s -> %s (ativas: %d)", id, r.Method, r.URL.Path, label, target.Host, active)

	m := &streamMetrics{id: id, modelLabel: label, start: start, status: http.StatusOK}
	mw := &metricsWriter{ResponseWriter: w, m: m}
	proxy.ServeHTTP(mw, r)
	m.finalize()

	remaining := rt.inFlight.Load() - 1
	log.Printf("#%d [DONE]  %s %s model=%s -> %s | %s (ativas: %d)", id, r.Method, r.URL.Path, label, target.Host, m.summary(time.Now()), remaining)
}

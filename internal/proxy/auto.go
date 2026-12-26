package proxy

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

const maxAutoSessions = 1024

type autoDecision struct {
	targetRoute string
	reason      string
}

type sessionPin struct {
	tier     string // "small" ou "large"
	lastSeen time.Time
}

type autoRouter struct {
	alias            string
	smallRoute       string
	largeRoute       string
	maxSmallBytes    int
	maxSmallMessages int
	sessionAffinity  bool

	mu       sync.Mutex
	sessions map[string]sessionPin
}

func newAutoRouter(cfg *AutoConfig) *autoRouter {
	if cfg == nil {
		return nil
	}
	return &autoRouter{
		alias:            strings.ToLower(strings.TrimSpace(cfg.effectiveAlias())),
		smallRoute:       strings.ToLower(strings.TrimSpace(cfg.Small)),
		largeRoute:       strings.ToLower(strings.TrimSpace(cfg.Large)),
		maxSmallBytes:    cfg.effectiveMaxSmallBytes(),
		maxSmallMessages: cfg.effectiveMaxSmallMessages(),
		sessionAffinity:  cfg.affinityEnabled(),
		sessions:         make(map[string]sessionPin),
	}
}

func (ar *autoRouter) matches(model string) bool {
	return ar != nil && strings.ToLower(strings.TrimSpace(model)) == ar.alias
}

type autoInspectPayload struct {
	System   json.RawMessage   `json:"system"`
	Messages []json.RawMessage `json:"messages"`
	Tools    []json.RawMessage `json:"tools"`
	Thinking json.RawMessage   `json:"thinking"`
}

func hasThinkingEnabled(raw json.RawMessage) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var t struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &t) != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(t.Type)) {
	case "enabled", "adaptive":
		return true
	default:
		return false
	}
}

func sessionKey(p *autoInspectPayload) (string, bool) {
	if len(p.Messages) == 0 {
		return "", false
	}
	h := sha256.New()
	if len(p.System) > 0 && string(p.System) != "null" {
		h.Write(p.System)
		h.Write([]byte{0})
	}
	h.Write(p.Messages[0])
	sum := h.Sum(nil)
	return string(sum[:16]), true
}

func (ar *autoRouter) decide(body []byte) autoDecision {
	var p autoInspectPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return autoDecision{targetRoute: ar.largeRoute, reason: "parse_fallback"}
	}

	var key string
	var hasKey bool
	if ar.sessionAffinity {
		key, hasKey = sessionKey(&p)
		if hasKey {
			ar.mu.Lock()
			if pin, ok := ar.sessions[key]; ok && pin.tier == "large" {
				pin.lastSeen = time.Now()
				ar.sessions[key] = pin
				ar.mu.Unlock()
				return autoDecision{targetRoute: ar.largeRoute, reason: "session_large"}
			}
			ar.mu.Unlock()
		}
	}

	tier := "small"
	reason := "heuristic_small"
	switch {
	case hasThinkingEnabled(p.Thinking):
		tier, reason = "large", "thinking"
	case len(p.Tools) > 0:
		tier, reason = "large", "tools"
	case len(body) > ar.maxSmallBytes:
		tier, reason = "large", "body_size"
	case len(p.Messages) > ar.maxSmallMessages:
		tier, reason = "large", "messages_count"
	}

	if ar.sessionAffinity && hasKey {
		ar.pinSession(key, tier)
	}

	if tier == "large" {
		return autoDecision{targetRoute: ar.largeRoute, reason: reason}
	}
	return autoDecision{targetRoute: ar.smallRoute, reason: reason}
}

func (ar *autoRouter) pinSession(key, tier string) {
	now := time.Now()
	ar.mu.Lock()
	defer ar.mu.Unlock()

	if existing, ok := ar.sessions[key]; ok {
		if existing.tier == "large" {
			existing.lastSeen = now
			ar.sessions[key] = existing
			return
		}
		ar.sessions[key] = sessionPin{tier: tier, lastSeen: now}
		return
	}

	if len(ar.sessions) >= maxAutoSessions {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, v := range ar.sessions {
			if first || v.lastSeen.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastSeen
				first = false
			}
		}
		delete(ar.sessions, oldestKey)
	}
	ar.sessions[key] = sessionPin{tier: tier, lastSeen: now}
}

func rewriteModelField(body []byte, newModel string) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return body
	}
	encoded, err := json.Marshal(newModel)
	if err != nil {
		return body
	}
	fields["model"] = encoded
	out, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return out
}

package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	maxAutoSessions    = 1024
	maxClassifierCache = 256
	classifierCacheTTL = 30 * time.Minute
	similarThreshold   = 0.75
)

type cachedClassification struct {
	normHash string
	tokens   map[string]struct{}
	tier     string
	created  time.Time
}

type autoDecision struct {
	targetRoute string
	reason      string
}

type sessionPin struct {
	tier     string // "small" ou "large"
	lastSeen time.Time
}

type autoRouter struct {
	alias               string
	smallRoute          string
	mediumRoute         string
	largeRoute          string
	maxSmallBytes       int
	maxSmallMessages    int
	maxMediumBytes      int
	maxMediumMessages   int
	mediumMaxConcurrent int
	mediumOverflow      string
	sessionAffinity     bool
	allowTools          bool
	allowThinking       bool
	toolResultsToSmall  bool
	taskRouting         bool
	llmClassifier       bool
	classifierTimeout   time.Duration

	mu       sync.Mutex
	sessions map[string]sessionPin
	clfCache []cachedClassification
}

func newAutoRouter(cfg *AutoConfig) *autoRouter {
	if cfg == nil {
		return nil
	}
	overflow := strings.ToLower(strings.TrimSpace(cfg.MediumOverflow))
	if overflow != "small" && overflow != "large" {
		overflow = "large"
	}
	clfTimeout := time.Duration(cfg.ClassifierTimeoutSeconds) * time.Second
	if clfTimeout <= 0 {
		clfTimeout = 5 * time.Second
	}
	return &autoRouter{
		alias:               strings.ToLower(strings.TrimSpace(cfg.effectiveAlias())),
		smallRoute:          strings.ToLower(strings.TrimSpace(cfg.Small)),
		mediumRoute:         strings.ToLower(strings.TrimSpace(cfg.Medium)),
		largeRoute:          strings.ToLower(strings.TrimSpace(cfg.Large)),
		maxSmallBytes:       cfg.effectiveMaxSmallBytes(),
		maxSmallMessages:    cfg.effectiveMaxSmallMessages(),
		maxMediumBytes:      cfg.MaxMediumBytes,
		maxMediumMessages:   cfg.MaxMediumMessages,
		mediumMaxConcurrent: cfg.MediumMaxConcurrent,
		mediumOverflow:      overflow,
		sessionAffinity:     cfg.affinityEnabled(),
		allowTools:          cfg.AllowTools,
		allowThinking:       cfg.AllowThinking,
		toolResultsToSmall:  cfg.ToolResultsToSmall,
		taskRouting:         cfg.TaskRouting,
		llmClassifier:       cfg.LLMClassifier,
		classifierTimeout:   clfTimeout,
		sessions:            make(map[string]sessionPin),
	}
}

func normalizeForCache(s string) string {
	var b strings.Builder
	lastSpace := true
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r >= 192 {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func tokenSet(norm string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, tok := range strings.Fields(norm) {
		if len(tok) >= 2 {
			set[tok] = struct{}{}
		}
	}
	return set
}

func jaccardSimilarity(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	small, big := a, b
	if len(a) > len(b) {
		small, big = b, a
	}
	inter := 0
	for k := range small {
		if _, ok := big[k]; ok {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func (ar *autoRouter) tierDecision(tier, reason string) autoDecision {
	switch tier {
	case "large":
		return autoDecision{targetRoute: ar.largeRoute, reason: reason}
	case "medium":
		if ar.mediumRoute != "" {
			return autoDecision{targetRoute: ar.mediumRoute, reason: reason}
		}
		return autoDecision{targetRoute: ar.largeRoute, reason: reason}
	default:
		return autoDecision{targetRoute: ar.smallRoute, reason: reason}
	}
}

func (ar *autoRouter) lookupClassifierCache(norm string, tokens map[string]struct{}) (autoDecision, bool) {
	now := time.Now()
	hashBytes := sha256.Sum256([]byte(norm))
	hash := string(hashBytes[:16])

	ar.mu.Lock()
	defer ar.mu.Unlock()

	bestSim := 0.0
	bestTier := ""
	for i := len(ar.clfCache) - 1; i >= 0; i-- {
		e := ar.clfCache[i]
		if now.Sub(e.created) > classifierCacheTTL {
			continue
		}
		if e.normHash == hash {
			return ar.tierDecision(e.tier, "llm_cache:"+e.tier), true
		}
		if len(tokens) >= 3 && len(e.tokens) >= 3 {
			if sim := jaccardSimilarity(tokens, e.tokens); sim >= similarThreshold && sim > bestSim {
				bestSim = sim
				bestTier = e.tier
			}
		}
	}
	if bestTier != "" {
		return ar.tierDecision(bestTier, "llm_sim:"+bestTier), true
	}
	return autoDecision{}, false
}

func (ar *autoRouter) storeClassifierCache(norm string, tokens map[string]struct{}, tier string) {
	hashBytes := sha256.Sum256([]byte(norm))
	entry := cachedClassification{
		normHash: string(hashBytes[:16]),
		tokens:   tokens,
		tier:     tier,
		created:  time.Now(),
	}

	ar.mu.Lock()
	defer ar.mu.Unlock()

	if len(ar.clfCache) >= maxClassifierCache {
		// Remove os mais antigos mantendo o tamanho limitado
		copy(ar.clfCache, ar.clfCache[1:])
		ar.clfCache[len(ar.clfCache)-1] = entry
		return
	}
	ar.clfCache = append(ar.clfCache, entry)
}

func (ar *autoRouter) classifyWithSmall(parentCtx context.Context, smallURL *url.URL, smallModel, apiKey, userText string) (autoDecision, bool) {
	if ar == nil || !ar.llmClassifier || smallURL == nil {
		return autoDecision{}, false
	}
	trimmed := strings.TrimSpace(userText)
	if trimmed == "" {
		return autoDecision{}, false
	}
	if len(trimmed) > 1200 {
		trimmed = trimmed[:1200]
	}

	norm := normalizeForCache(trimmed)
	tokens := tokenSet(norm)
	if norm != "" {
		if dec, hit := ar.lookupClassifierCache(norm, tokens); hit {
			return dec, true
		}
	}

	prompt := "Classifique a complexidade da tarefa de programação abaixo respondendo APENAS UMA PALAVRA: SMALL, MEDIUM ou LARGE.\n" +
		"- SMALL: tarefa simples, curta ou repetitiva (commit, resumo, listar, status, explicação rápida, typo, lint, rodar teste/build, continuação).\n" +
		"- MEDIUM: tarefa normal de código (implementar função/endpoint/struct, editar arquivo, criar teste, corrigir bug pontual).\n" +
		"- LARGE: tarefa pesada/complexa (arquitetura, refatoração ampla, migração, segurança, concorrência/race condition, investigação profunda, plano do zero).\n\n" +
		"Tarefa:\n" + trimmed + "\n\nResposta:"

	payload := map[string]any{
		"model":       smallModel,
		"max_tokens":  16,
		"temperature": 0,
		"stream":      false,
		"messages": []map[string]string{
			{"role": "user", "content": prompt},
		},
	}
	reqBytes, err := json.Marshal(payload)
	if err != nil {
		return autoDecision{}, false
	}

	base := strings.TrimSuffix(smallURL.String(), "/")
	endpoint := base + "/v1/messages"
	if strings.HasSuffix(base, "/v1") {
		endpoint = base + "/messages"
	}

	ctx, cancel := context.WithTimeout(parentCtx, ar.classifierTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBytes))
	if err != nil {
		return autoDecision{}, false
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("x-api-key", apiKey)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return autoDecision{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return autoDecision{}, false
	}

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return autoDecision{}, false
	}

	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(respBytes, &parsed) != nil {
		return autoDecision{}, false
	}

	var out strings.Builder
	for _, b := range parsed.Content {
		if b.Type == "" || strings.EqualFold(b.Type, "text") {
			out.WriteString(b.Text)
			out.WriteByte(' ')
		}
	}
	answer := strings.ToUpper(strings.TrimSpace(out.String()))
	var tier string
	switch {
	case strings.Contains(answer, "LARGE"):
		tier = "large"
	case strings.Contains(answer, "MEDIUM"):
		tier = "medium"
	case strings.Contains(answer, "SMALL"):
		tier = "small"
	default:
		return autoDecision{}, false
	}
	if norm != "" {
		ar.storeClassifierCache(norm, tokens, tier)
	}
	return ar.tierDecision(tier, "llm:"+tier), true
}

func (ar *autoRouter) overflowIfMediumBusy(d autoDecision, mediumActive int64) autoDecision {
	if ar == nil || ar.mediumRoute == "" || ar.mediumMaxConcurrent <= 0 {
		return d
	}
	if d.targetRoute != ar.mediumRoute || mediumActive < int64(ar.mediumMaxConcurrent) {
		return d
	}
	if ar.mediumOverflow == "small" {
		return autoDecision{targetRoute: ar.smallRoute, reason: "medium_busy_to_small"}
	}
	return autoDecision{targetRoute: ar.largeRoute, reason: "medium_busy_to_large"}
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

func stripInjectedBlocks(s string) string {
	// Harnesses como Claude Code injetam <system-reminder>...</system-reminder>
	// dentro de mensagens role="user", inflando o tamanho e poluindo keywords.
	for {
		start := strings.Index(s, "<system-reminder>")
		if start < 0 {
			break
		}
		end := strings.Index(s[start:], "</system-reminder>")
		if end < 0 {
			s = s[:start]
			break
		}
		s = s[:start] + " " + s[start+end+len("</system-reminder>"):]
	}
	return strings.TrimSpace(s)
}

func extractLastUserText(messages []json.RawMessage) (text string, hasToolResult bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(messages[i], &msg) != nil {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(msg.Role), "user") {
			continue
		}
		var plain string
		if json.Unmarshal(msg.Content, &plain) == nil {
			return stripInjectedBlocks(plain), false
		}
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(msg.Content, &blocks) == nil {
			var parts []string
			for _, b := range blocks {
				switch strings.ToLower(strings.TrimSpace(b.Type)) {
				case "tool_result":
					hasToolResult = true
				case "text":
					if t := stripInjectedBlocks(b.Text); t != "" {
						parts = append(parts, t)
					}
				}
			}
			return strings.TrimSpace(strings.Join(parts, "\n")), hasToolResult
		}
		return "", false
	}
	return "", false
}

var trivialTaskHints = []string{
	"resum", "titulo", "título", "title", "commit", "changelog",
	"expliq", "explain", "list ", "listar", "mostr", "show ",
	"status", "diff", "format", "lint", "renome", "rename",
	"typo", "ortografia", "traduz", "translat", "rode ", "roda ",
	"run ", "testes", "build", "continua", "continue", "prossiga",
	"ok", "obrigad", "valeu", "oi", "olá", "ping",
}

var hardTaskHints = []string{
	"arquitet", "architect", "redesign", "refator", "refactor",
	"migra", "migrat", "seguranç", "seguranca", "security", "vulnerab",
	"oauth", "autentica", "concorrên", "concorren", "concurrency",
	"race condition", "deadlock", "memory leak", "performance",
	"otimiz", "optimiz", "investigu", "root cause", "causa raiz",
	"stack trace", "traceback", "do zero", "from scratch",
	"planej", "plano completo", "design", "sistema inteiro",
}

var mediumTaskHints = []string{
	"adicion", "add ", "implement", "cria", "criar", "create ",
	"endpoint", "função", "funcao", "function", "método", "metodo",
	"struct", "classe", "class ", "componente", "component",
	"corrige", "corrigir", "fix ", "bug", "erro", "error",
	"teste", "unit test", "ajusta", "ajustar", "altera", "alterar",
}

func classifyTask(text string, hasToolResult bool, bodyLen, msgCount int, ar *autoRouter) (tier string, reason string) {
	lower := strings.ToLower(strings.TrimSpace(text))
	if hasToolResult && lower == "" && bodyLen <= ar.maxSmallBytes {
		return "small", "task_tool_result"
	}

	score := 0
	var signals []string

	// 1. Sinais no prompt real do usuário (já sem <system-reminder>)
	for _, kw := range hardTaskHints {
		if strings.Contains(lower, kw) {
			score += 3
			signals = append(signals, "hard:"+kw)
			break
		}
	}
	hasMedium := false
	for _, kw := range mediumTaskHints {
		if strings.Contains(lower, kw) {
			hasMedium = true
			signals = append(signals, "med:"+kw)
			break
		}
	}
	hasTrivial := false
	for _, kw := range trivialTaskHints {
		if strings.Contains(lower, kw) {
			hasTrivial = true
			signals = append(signals, "triv:"+kw)
			break
		}
	}

	if hasTrivial && !hasMedium && score == 0 && len(lower) <= 220 {
		score -= 2
	} else if hasMedium {
		score += 1
	}

	// 2. Tamanho do prompt real do usuário (ignora blocos injetados)
	switch {
	case len(lower) >= 1200:
		score += 3
		signals = append(signals, "len>=1200")
	case len(lower) >= 400:
		score += 1
		signals = append(signals, "len>=400")
	case len(lower) > 0 && len(lower) <= 100 && score <= 0:
		score -= 1
	}

	// 3. Blocos de código/log colados no último prompt
	if strings.Count(text, "```") >= 2 {
		score += 1
		signals = append(signals, "codeblock")
	}

	// 4. Saturação de contexto / conversa muito longa
	if ar.maxMediumBytes > 0 && bodyLen > ar.maxMediumBytes {
		score += 3
		signals = append(signals, "body>med")
	} else if bodyLen > ar.maxSmallBytes {
		score += 1
		signals = append(signals, "body>small")
	}
	if ar.maxMediumMessages > 0 && msgCount > ar.maxMediumMessages && !hasTrivial {
		score += 2
		signals = append(signals, "msgs>med")
	} else if msgCount > ar.maxSmallMessages && !hasTrivial {
		score += 1
		signals = append(signals, "msgs>small")
	}

	detail := strings.Join(signals, ",")
	if detail == "" {
		detail = "default"
	}

	switch {
	case score >= 3:
		return "large", "task_large:" + detail
	case score >= 1:
		if ar.mediumRoute != "" {
			return "medium", "task_medium:" + detail
		}
		return "large", "task_medium:" + detail
	default:
		return "small", "task_small:" + detail
	}
}

func lastMessageHasToolResult(messages []json.RawMessage) bool {
	if len(messages) == 0 {
		return false
	}
	var msg struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(messages[len(messages)-1], &msg) != nil {
		return false
	}
	// Formato OpenAI (/v1/chat/completions): role="tool"
	if strings.EqualFold(strings.TrimSpace(msg.Role), "tool") {
		return true
	}
	// Formato Anthropic (/v1/messages): content[].type="tool_result"
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(msg.Content, &blocks) != nil {
		return false
	}
	for _, block := range blocks {
		if strings.EqualFold(strings.TrimSpace(block.Type), "tool_result") {
			return true
		}
	}
	return false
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

func detectToolLoop(messages []json.RawMessage) (string, bool) {
	if len(messages) < 4 {
		return "", false
	}

	// 1. Conta quantos turnos recentes são retornos de ferramenta sem texto novo do usuário
	// (suporta tanto OpenAI role="tool" quanto Anthropic role="user" com tool_result).
	consecutiveToolResults := 0
	errorToolResults := 0
	for i := len(messages) - 1; i >= 0; i-- {
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(messages[i], &msg) != nil {
			break
		}
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		if role == "assistant" {
			continue
		}
		if role == "tool" {
			consecutiveToolResults++
			if consecutiveToolResults >= 6 {
				break
			}
			continue
		}
		if role != "user" {
			break
		}
		var blocks []struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			IsError bool   `json:"is_error"`
		}
		if json.Unmarshal(msg.Content, &blocks) != nil {
			break
		}
		hasTR := false
		hasUserText := false
		hasErr := false
		for _, b := range blocks {
			switch strings.ToLower(strings.TrimSpace(b.Type)) {
			case "tool_result":
				hasTR = true
				if b.IsError {
					hasErr = true
				}
			case "text":
				if stripInjectedBlocks(b.Text) != "" {
					hasUserText = true
				}
			}
		}
		if hasUserText || !hasTR {
			break
		}
		consecutiveToolResults++
		if hasErr {
			errorToolResults++
		}
		if consecutiveToolResults >= 6 {
			break
		}
	}

	if errorToolResults >= 2 {
		return "loop:tool_errors", true
	}

	// 2. Verifica chamadas idênticas nas últimas 3 mensagens assistant
	// (suporta Anthropic content[].type="tool_use" e OpenAI tool_calls[].function).
	seenCalls := make(map[string]int)
	assistantChecked := 0
	for i := len(messages) - 1; i >= 0 && assistantChecked < 3; i-- {
		var msg struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			ToolCalls []struct {
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		if json.Unmarshal(messages[i], &msg) != nil {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(msg.Role), "assistant") {
			continue
		}
		assistantChecked++

		// Formato OpenAI: tool_calls[].function
		for _, tc := range msg.ToolCalls {
			if tc.Function.Name == "" {
				continue
			}
			sig := tc.Function.Name + ":" + strings.TrimSpace(tc.Function.Arguments)
			seenCalls[sig]++
			if seenCalls[sig] >= 2 {
				return "loop:same_tool", true
			}
		}

		// Formato Anthropic: content[].type="tool_use"
		var blocks []struct {
			Type  string          `json:"type"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal(msg.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if !strings.EqualFold(strings.TrimSpace(b.Type), "tool_use") || b.Name == "" {
				continue
			}
			sig := b.Name + ":" + strings.TrimSpace(string(b.Input))
			seenCalls[sig]++
			if seenCalls[sig] >= 2 {
				return "loop:same_tool", true
			}
		}
	}

	// Observação: não escalamos apenas por muitos tool_results consecutivos
	// porque agentes em tarefas normais encadeiam dezenas de chamadas diferentes.
	return "", false
}

func (ar *autoRouter) escalateIfSmallLoop(d autoDecision, body []byte) autoDecision {
	if ar == nil || d.targetRoute != ar.smallRoute {
		return d
	}
	var p autoInspectPayload
	if json.Unmarshal(body, &p) != nil {
		return d
	}
	reason, stuck := detectToolLoop(p.Messages)
	if !stuck {
		return d
	}
	if ar.mediumRoute != "" {
		return autoDecision{targetRoute: ar.mediumRoute, reason: reason}
	}
	return autoDecision{targetRoute: ar.largeRoute, reason: reason}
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
	if loopReason, stuck := detectToolLoop(p.Messages); stuck {
		if ar.mediumRoute != "" {
			tier, reason = "medium", loopReason
		} else {
			tier, reason = "large", loopReason
		}
	} else {
		switch {
		case ar.toolResultsToSmall && lastMessageHasToolResult(p.Messages) && len(body) <= ar.maxSmallBytes:
			tier, reason = "small", "tool_result"
		case !ar.allowThinking && hasThinkingEnabled(p.Thinking):
			tier, reason = "large", "thinking"
		case !ar.allowTools && len(p.Tools) > 0:
			tier, reason = "large", "tools"
		case ar.taskRouting:
			text, hasTR := extractLastUserText(p.Messages)
			tier, reason = classifyTask(text, hasTR, len(body), len(p.Messages), ar)
		case ar.mediumRoute != "" && ar.maxMediumBytes > 0 && len(body) > ar.maxMediumBytes:
			tier, reason = "large", "body_size_large"
		case ar.mediumRoute != "" && ar.maxMediumMessages > 0 && len(p.Messages) > ar.maxMediumMessages:
			tier, reason = "large", "messages_count_large"
		case len(body) > ar.maxSmallBytes:
			if ar.mediumRoute != "" {
				tier, reason = "medium", "body_size"
			} else {
				tier, reason = "large", "body_size"
			}
		case len(p.Messages) > ar.maxSmallMessages:
			if ar.mediumRoute != "" {
				tier, reason = "medium", "messages_count"
			} else {
				tier, reason = "large", "messages_count"
			}
		}
	}

	if ar.sessionAffinity && hasKey {
		ar.pinSession(key, tier)
	}

	switch tier {
	case "large":
		return autoDecision{targetRoute: ar.largeRoute, reason: reason}
	case "medium":
		return autoDecision{targetRoute: ar.mediumRoute, reason: reason}
	default:
		return autoDecision{targetRoute: ar.smallRoute, reason: reason}
	}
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

func stripThinkingField(body []byte) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return body
	}
	if _, ok := fields["thinking"]; !ok {
		return body
	}
	delete(fields, "thinking")
	out, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return out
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

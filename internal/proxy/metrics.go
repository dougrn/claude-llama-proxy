package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

type streamMetrics struct {
	id           uint64
	modelLabel   string
	status       int
	start        time.Time
	firstToken   time.Time
	inputTokens  int
	outputTokens int
	lineBuf      bytes.Buffer
	jsonBuf      bytes.Buffer
	isSSE        bool
	isJSON       bool
}

type metricsWriter struct {
	http.ResponseWriter
	m           *streamMetrics
	wroteHeader bool
}

func (mw *metricsWriter) detectContentType() {
	if mw.m.isSSE || mw.m.isJSON {
		return
	}
	ct := strings.ToLower(mw.Header().Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		mw.m.isSSE = true
	} else if strings.Contains(ct, "application/json") {
		mw.m.isJSON = true
	}
}

func (mw *metricsWriter) WriteHeader(code int) {
	if !mw.wroteHeader {
		mw.m.status = code
		mw.wroteHeader = true
		mw.detectContentType()
	}
	mw.ResponseWriter.WriteHeader(code)
}

func (mw *metricsWriter) Write(p []byte) (int, error) {
	if !mw.wroteHeader {
		mw.m.status = http.StatusOK
		mw.wroteHeader = true
		mw.detectContentType()
	}
	mw.m.observe(p)
	return mw.ResponseWriter.Write(p)
}

func (mw *metricsWriter) Flush() {
	if fl, ok := mw.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (m *streamMetrics) observe(p []byte) {
	if m.isSSE {
		m.lineBuf.Write(p)
		for {
			b := m.lineBuf.Bytes()
			idx := bytes.IndexByte(b, '\n')
			if idx < 0 {
				break
			}
			line := strings.TrimSpace(string(b[:idx]))
			m.lineBuf.Next(idx + 1)
			m.parseSSELine(line)
		}
		return
	}
	if m.isJSON && m.jsonBuf.Len() < 1<<20 {
		m.jsonBuf.Write(p)
	}
}

func (m *streamMetrics) finalize() {
	if m.isSSE && m.lineBuf.Len() > 0 {
		m.parseSSELine(strings.TrimSpace(m.lineBuf.String()))
		m.lineBuf.Reset()
	}
	if m.isJSON && m.jsonBuf.Len() > 0 {
		var resp struct {
			Usage struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(m.jsonBuf.Bytes(), &resp) == nil {
			if resp.Usage.InputTokens > 0 {
				m.inputTokens = resp.Usage.InputTokens
			}
			if resp.Usage.OutputTokens > 0 {
				m.outputTokens = resp.Usage.OutputTokens
			}
		}
		m.jsonBuf.Reset()
	}
}

func (m *streamMetrics) parseSSELine(line string) {
	if !strings.HasPrefix(line, "data:") {
		return
	}
	raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if raw == "" || raw == "[DONE]" {
		return
	}
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Usage struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		} `json:"message"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal([]byte(raw), &ev) != nil {
		return
	}
	if ev.Type == "content_block_delta" && m.firstToken.IsZero() {
		m.firstToken = time.Now()
		if m.id > 0 {
			log.Printf("#%d [TTFT]  model=%s | %s", m.id, m.modelLabel, m.firstToken.Sub(m.start).Round(time.Millisecond))
		}
	}
	if ev.Message.Usage.InputTokens > 0 {
		m.inputTokens = ev.Message.Usage.InputTokens
	}
	if ev.Usage.InputTokens > 0 {
		m.inputTokens = ev.Usage.InputTokens
	}
	if ev.Message.Usage.OutputTokens > 0 {
		m.outputTokens = ev.Message.Usage.OutputTokens
	}
	if ev.Usage.OutputTokens > 0 {
		m.outputTokens = ev.Usage.OutputTokens
	}
}

func (m *streamMetrics) summary(end time.Time) string {
	total := end.Sub(m.start)
	parts := []string{fmt.Sprintf("%d", m.status)}
	if m.inputTokens > 0 || m.outputTokens > 0 {
		parts = append(parts, fmt.Sprintf("in=%d out=%d", m.inputTokens, m.outputTokens))
	}
	if !m.firstToken.IsZero() {
		ttft := m.firstToken.Sub(m.start)
		parts = append(parts, fmt.Sprintf("ttft=%s", ttft.Round(time.Millisecond)))
		if m.outputTokens > 0 {
			genDur := end.Sub(m.firstToken)
			if genDur <= 0 {
				genDur = total
			}
			tps := float64(m.outputTokens) / genDur.Seconds()
			parts = append(parts, fmt.Sprintf("%.1f t/s", tps))
		}
	} else if m.outputTokens > 0 && total > 0 {
		tps := float64(m.outputTokens) / total.Seconds()
		parts = append(parts, fmt.Sprintf("%.1f t/s", tps))
	}
	parts = append(parts, fmt.Sprintf("total=%s", total.Round(time.Millisecond)))
	return strings.Join(parts, " | ")
}

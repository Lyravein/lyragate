// Package mockupstream provides scripted, test-only HTTP responses for the
// Cloud Code API. Production packages do not import it.
package mockupstream

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	LoadCodeAssist = "/v1internal:loadCodeAssist"
	OnboardUser    = "/v1internal:onboardUser"
	Generate       = "/v1internal:generateContent"
	StreamGenerate = "/v1internal:streamGenerateContent"
)

type Step struct {
	Status    int
	Header    http.Header
	Body      []byte
	Chunks    [][]byte
	Delay     time.Duration
	Hang      bool
	DropAfter int
}

type Record struct {
	Sequence int         `json:"sequence"`
	Endpoint string      `json:"endpoint"`
	Query    string      `json:"query,omitempty"`
	Account  string      `json:"account"`
	Method   string      `json:"method"`
	Header   http.Header `json:"header"`
	Body     []byte      `json:"body"`
	JSON     any         `json:"json,omitempty"`
}

type Server struct {
	mu       sync.Mutex
	steps    map[string][]Step
	records  []Record
	tokens   map[string]string
	sequence int
}

func New() *Server {
	return &Server{steps: make(map[string][]Step), tokens: make(map[string]string)}
}

func (s *Server) SetAccountToken(account, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[token] = account
}

func (s *Server) Script(endpoint string, steps ...Step) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steps[endpoint] = append(s.steps[endpoint], cloneSteps(steps)...)
}

func (s *Server) Records() []Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Record, len(s.records))
	for i, record := range s.records {
		out[i] = record
		out[i].Header = record.Header.Clone()
		out[i].Body = bytes.Clone(record.Body)
	}
	return out
}

func (s *Server) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = nil
	s.sequence = 0
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	endpoint := r.URL.Path
	body, _ := io.ReadAll(r.Body)
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	var contractErr string
	if endpoint == Generate || endpoint == StreamGenerate {
		contractErr = validateGenerateRequest(body)
	}
	s.mu.Lock()
	s.sequence++
	account := s.tokens[token]
	if account == "" && token != "" {
		account = "unmapped"
	}
	record := Record{Sequence: s.sequence, Endpoint: endpoint, Query: r.URL.RawQuery, Account: account, Method: r.Method, Header: r.Header.Clone(), Body: bytes.Clone(body)}
	var decoded any
	if json.Unmarshal(body, &decoded) == nil {
		record.JSON = decoded
	}
	s.records = append(s.records, record)
	var step Step
	if contractErr == "" {
		if queue := s.steps[endpoint]; len(queue) > 0 {
			step, s.steps[endpoint] = queue[0], queue[1:]
		}
	}
	s.mu.Unlock()
	if contractErr != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"code":    http.StatusBadRequest,
				"message": contractErr,
				"status":  "INVALID_ARGUMENT",
			},
		})
		return
	}
	if step.Status == 0 {
		step.Status = http.StatusOK
	}
	if step.Hang {
		<-r.Context().Done()
		return
	}
	if step.Delay > 0 {
		timer := time.NewTimer(step.Delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.Context().Done():
			return
		}
	}
	for name, values := range step.Header {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	if len(step.Chunks) == 0 {
		if endpoint == StreamGenerate && step.Status == http.StatusOK && r.URL.Query().Get("alt") != "sse" {
			if jsonArray, ok := sseEventsToJSONArray([][]byte{step.Body}); ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(step.Status)
				_, _ = w.Write(jsonArray)
				return
			}
		}
		w.WriteHeader(step.Status)
		_, _ = w.Write(step.Body)
		return
	}
	if endpoint == StreamGenerate && step.Status == http.StatusOK && r.URL.Query().Get("alt") != "sse" {
		if jsonArray, ok := sseEventsToJSONArray(step.Chunks); ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(step.Status)
			_, _ = w.Write(jsonArray)
			return
		}
	}
	w.WriteHeader(step.Status)
	flusher, _ := w.(http.Flusher)
	for i, chunk := range step.Chunks {
		if _, err := w.Write(chunk); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		if step.DropAfter > 0 && i+1 >= step.DropAfter {
			panic(http.ErrAbortHandler)
		}
	}
}

func (s *Server) URL() *url.URL {
	return &url.URL{Scheme: "http", Host: "mockupstream.invalid"}
}

// CapturedStreamChunks builds SSE chunks matching the live Cloud Code
// streamGenerateContent?alt=sse wire format: response wrapper, opening
// empty-text thought part with usageMetadata, text parts, and final candidate
// finishReason alongside thoughtSignature and empty text.
func CapturedStreamChunks(texts ...string) [][]byte {
	chunks := make([][]byte, 0, len(texts)+2)
	chunks = append(chunks, formatSSEEvent(map[string]any{
		"response": map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"thought": true, "text": ""}},
				},
			}},
			"usageMetadata": map[string]any{
				"promptTokenCount": 14,
				"totalTokenCount":  14,
			},
			"modelVersion": "gemini-2.5-flash",
			"responseId":   "resp-live-1",
		},
		"traceId":  "trace-live-1",
		"metadata": map[string]any{},
	}))
	for _, text := range texts {
		chunks = append(chunks, formatSSEEvent(map[string]any{
			"response": map[string]any{
				"candidates": []any{map[string]any{
					"content": map[string]any{
						"role":  "model",
						"parts": []any{map[string]any{"text": text}},
					},
				}},
				"usageMetadata": map[string]any{
					"promptTokenCount":     14,
					"candidatesTokenCount": 2,
					"totalTokenCount":      16,
				},
				"modelVersion": "gemini-2.5-flash",
				"responseId":   "resp-live-1",
			},
			"traceId":  "trace-live-1",
			"metadata": map[string]any{},
		}))
	}
	chunks = append(chunks, formatSSEEvent(map[string]any{
		"response": map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"thoughtSignature": "sig-live-final", "text": ""}},
				},
				"finishReason": "STOP",
			}},
			"usageMetadata": map[string]any{
				"promptTokenCount":     14,
				"candidatesTokenCount": 5,
				"thoughtsTokenCount":   2,
				"totalTokenCount":      21,
			},
			"modelVersion": "gemini-2.5-flash",
			"responseId":   "resp-live-1",
		},
		"traceId":  "trace-live-1",
		"metadata": map[string]any{},
	}))
	return chunks
}

// CapturedDeadStreamChunks builds truncated SSE chunks matching the live
// response-wrapped shape without a closing finishReason chunk.
func CapturedDeadStreamChunks(texts ...string) [][]byte {
	full := CapturedStreamChunks(texts...)
	return full[:len(full)-1]
}

// CapturedStreamErrorChunk builds a mid-stream SSE error event matching
// upstream error chunks.
func CapturedStreamErrorChunk(code int, status, message string) []byte {
	return formatSSEEvent(map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
			"status":  status,
		},
	})
}

func formatSSEEvent(payload any) []byte {
	b, _ := json.Marshal(payload)
	return []byte("data: " + string(b) + "\n\n")
}

func sseEventsToJSONArray(chunks [][]byte) ([]byte, bool) {
	var items []json.RawMessage
	for _, chunk := range chunks {
		for _, line := range strings.Split(string(chunk), "\n") {
			trimmed := strings.TrimSpace(strings.TrimRight(line, "\r"))
			if !strings.HasPrefix(trimmed, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if payload == "" || !json.Valid([]byte(payload)) {
				continue
			}
			items = append(items, json.RawMessage(payload))
		}
	}
	if len(items) == 0 {
		return nil, false
	}
	b, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return nil, false
	}
	return b, true
}

func validateGenerateRequest(body []byte) string {
	var env struct {
		Model   *string         `json:"model"`
		Request json.RawMessage `json:"request"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return "envelope must be a valid object"
	}
	if env.Model == nil || strings.TrimSpace(*env.Model) == "" {
		return "model is required and must be non-empty"
	}
	if len(bytes.TrimSpace(env.Request)) == 0 || string(bytes.TrimSpace(env.Request)) == "null" {
		return "request object is required"
	}
	var req struct {
		Contents []json.RawMessage `json:"contents"`
	}
	if err := json.Unmarshal(env.Request, &req); err != nil {
		return "request must be a valid object"
	}
	if len(req.Contents) == 0 {
		return "request.contents must be non-empty"
	}
	return ""
}

func cloneSteps(steps []Step) []Step {
	out := make([]Step, len(steps))
	for i, step := range steps {
		out[i] = step
		out[i].Header = step.Header.Clone()
		out[i].Body = bytes.Clone(step.Body)
		out[i].Chunks = make([][]byte, len(step.Chunks))
		for j := range step.Chunks {
			out[i].Chunks[j] = bytes.Clone(step.Chunks[j])
		}
	}
	return out
}

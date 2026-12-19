// Package routes implements the OpenAI-compatible /v1/models and
// /v1/chat/completions endpoints plus /health, delegating all generation to
// pipeline and never calling upstream directly.
package routes

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync"

	"lyragate/internal/catalog"
	"lyragate/internal/config"
	"lyragate/internal/health"
	"lyragate/internal/pacing"
	"lyragate/internal/pipeline"
	"lyragate/internal/stops"
	"lyragate/internal/variants"
)

// Dependencies wires routes to pipeline, catalog, stops, pacing, and health.
type Dependencies struct {
	Locked       bool
	Health       *health.Handler
	Catalog      *catalog.Catalog
	Orchestrator *pipeline.Orchestrator
	Stops        *stops.Controller
	Pacing       *pacing.Gate
	ActiveID     func() string        // active account id for control-plane pacing on lazy catalog fetch
	HiddenModels func(id string) bool // optional visibility filter applied only to /v1/models
}

// Register attaches /health, /v1/models, and /v1/chat/completions to mux.
func Register(mux *http.ServeMux, deps Dependencies) {
	if deps.Health != nil {
		mux.Handle("/health", deps.Health)
	}
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		handleModels(w, r, deps)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		handleChatCompletions(w, r, deps)
	})
}

func handleModels(w http.ResponseWriter, r *http.Request, deps Dependencies) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if deps.Catalog == nil {
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		return
	}

	// In locked mode or when stop states block control-plane calls, serve cache
	// only without any upstream call.
	canFetch := !deps.Locked
	var accID string
	if canFetch && deps.ActiveID != nil {
		accID = deps.ActiveID()
	}
	if canFetch && deps.Stops != nil {
		if err := deps.Stops.CheckControl(accID); err != nil {
			canFetch = false
		}
	}

	var models []catalog.Model
	if canFetch && accID != "" && deps.Pacing != nil {
		rel, err := deps.Pacing.AcquireControl(r.Context(), accID)
		if err == nil {
			models, _ = deps.Catalog.List(false)
			rel()
		} else {
			models = deps.Catalog.Snapshot()
		}
	} else if canFetch {
		models, _ = deps.Catalog.List(false)
	} else {
		models = deps.Catalog.Snapshot()
	}

	grouped := variants.GroupCatalogModels(models)
	items := make([]map[string]any, 0, len(grouped))
	for _, m := range grouped {
		if deps.HiddenModels != nil && deps.HiddenModels(m.ID) {
			continue
		}
		item := map[string]any{
			"id":       m.ID,
			"object":   "model",
			"owned_by": "aegis",
		}
		if m.InputTokens > 0 {
			item["context_length"] = m.InputTokens
		}
		if m.OutputTokens > 0 {
			item["max_output_tokens"] = m.OutputTokens
		}
		if len(m.ThinkingLevels) > 0 {
			item["thinking_levels"] = m.ThinkingLevels
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   items,
	})
}

func handleChatCompletions(w http.ResponseWriter, r *http.Request, deps Dependencies) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	if deps.Locked {
		writeOpenAIError(w, config.LockedHTTPStatus, "gateway is locked", "server_error")
		return
	}
	if deps.Orchestrator == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "pipeline unavailable", "server_error")
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "failed to read request body", "invalid_request_error")
		return
	}

	var probe struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &probe)

	var sink *sseSink
	if probe.Stream {
		sink = &sseSink{w: w}
	}

	res, err := deps.Orchestrator.Execute(r.Context(), body, sink)
	if err != nil {
		if sink != nil && sink.started {
			// Headers and bytes were already flushed: never return normally, abort HTTP stream.
			sink.Abort(err)
			return
		}
		var gerr *pipeline.GatewayError
		if errors.As(err, &gerr) {
			if gerr.RetryAfter > 0 {
				secs := int(math.Ceil(gerr.RetryAfter.Seconds()))
				if secs < 1 {
					secs = 1
				}
				w.Header().Set("Retry-After", strconv.Itoa(secs))
			}
			errType := "server_error"
			if gerr.HTTPStatus >= 400 && gerr.HTTPStatus < 500 {
				errType = "invalid_request_error"
			}
			writeOpenAIError(w, gerr.HTTPStatus, gerr.Error(), errType)
			return
		}
		writeOpenAIError(w, http.StatusBadGateway, err.Error(), "server_error")
		return
	}

	if probe.Stream {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(res.Body)
}

type sseSink struct {
	w       http.ResponseWriter
	flusher http.Flusher
	started bool
	aborted bool
	mu      sync.Mutex
}

func (s *sseSink) ensureStarted() {
	if s.started {
		return
	}
	s.started = true
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-cache")
	s.w.Header().Set("Connection", "keep-alive")
	s.w.WriteHeader(http.StatusOK)
	if f, ok := s.w.(http.Flusher); ok {
		s.flusher = f
		s.flusher.Flush()
	}
}

func (s *sseSink) WriteChunk(data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureStarted()
	if _, err := s.w.Write([]byte("data: ")); err != nil {
		return err
	}
	if _, err := s.w.Write(data); err != nil {
		return err
	}
	if _, err := s.w.Write([]byte("\n\n")); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

func (s *sseSink) WriteDone() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureStarted()
	if _, err := s.w.Write([]byte("data: [DONE]\n\n")); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

func (s *sseSink) Abort(err error) {
	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(http.ErrAbortHandler)
	}
	s.aborted = true
	s.ensureStarted()
	_, _ = s.w.Write([]byte(`data: {"error":{"message":"upstream stream aborted","type":"server_error"}}` + "\n\n"))
	if s.flusher != nil {
		s.flusher.Flush()
	}
	s.mu.Unlock()
	panic(http.ErrAbortHandler)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeOpenAIError(w http.ResponseWriter, status int, msg, errType string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
		},
	})
}

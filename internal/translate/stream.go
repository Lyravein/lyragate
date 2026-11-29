package translate

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ErrStreamSchema marks a malformed or unparseable SSE event mid-stream.
var ErrStreamSchema = errors.New("translate: invalid stream event")

// Status tells the caller whether the upstream stream ended with a parsed
// finishReason. Only StatusCompleted may be closed with a finish chunk and
// [DONE]; anything else is a dead stream that must be aborted.
type Status int

const (
	StatusCompleted Status = iota + 1
	StatusDead
)

// Chunk is one translated OpenAI chunk. Usage marks the usage-only chunk whose
// choices array is empty.
type Chunk struct {
	Data  []byte
	Usage bool
}

// StreamParser consumes an upstream SSE body and yields OpenAI chunks, one or
// more per valid event. Comments and keepalive lines are ignored. A parsed
// finishReason yields exactly one finish chunk; a usage event yields one usage
// chunk. After Next returns io.EOF, Status says whether the stream completed.
type StreamParser struct {
	Model   string
	Status  Status
	ID      string
	Created int64

	reader   *bufio.Reader
	pending  []Chunk
	finished bool
	eof      bool
}

func NewStreamParser(r io.Reader, model, id string, created int64) *StreamParser {
	return &StreamParser{Model: model, ID: id, Created: created, reader: bufio.NewReader(r)}
}

func (p *StreamParser) Next() (Chunk, error) {
	for {
		if len(p.pending) > 0 {
			chunk := p.pending[0]
			p.pending = p.pending[1:]
			return chunk, nil
		}
		if p.eof {
			if !p.finished {
				p.Status = StatusDead
			}
			return Chunk{}, io.EOF
		}
		line, err := p.reader.ReadString('\n')
		if err != nil && err != io.EOF {
			p.Status = StatusDead
			return Chunk{}, err
		}
		if err == io.EOF {
			p.eof = true
		}
		if line == "" {
			continue
		}
		trimmed := strings.TrimRight(strings.TrimSpace(line), "\r")
		if !strings.HasPrefix(trimmed, "data:") {
			continue // comment, keepalive, blank, or other field
		}
		payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
		if payload == "" {
			continue
		}
		if err := p.parseEvent(payload); err != nil {
			p.Status = StatusDead
			return Chunk{}, fmt.Errorf("%w: %w", ErrStreamSchema, err)
		}
	}
}

func (p *StreamParser) parseEvent(payload string) error {
	var event map[string]any
	if json.Unmarshal([]byte(payload), &event) != nil {
		return clientError("event SSE upstream bukan objek JSON")
	}
	if _, hasErr := event["error"]; hasErr {
		return clientError("event galat dari upstream")
	}
	response := event
	if opened, ok := event["response"].(map[string]any); ok {
		response = opened
		if _, hasErr := response["error"]; hasErr {
			return clientError("event galat dari upstream")
		}
	}
	var parts []map[string]any
	var calls []map[string]any
	finish := ""
	candidates, _ := response["candidates"].([]any)
	for _, item := range candidates {
		candidate, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if content, ok := candidate["content"].(map[string]any); ok {
			list, _ := content["parts"].([]any)
			for _, partItem := range list {
				part, ok := partItem.(map[string]any)
				if !ok {
					continue
				}
				parts = append(parts, part)
				if call := part["functionCall"]; call != nil {
					calls = append(calls, toolCall(call))
				}
			}
		}
		if reason, ok := candidate["finishReason"].(string); ok && reason != "" && reason != "FINISH_REASON_UNSPECIFIED" {
			finish = finishReasonOf(reason)
		}
	}
	for _, part := range parts {
		text, _ := part["text"].(string)
		if text == "" {
			continue
		}
		delta := map[string]any{"content": text}
		if thought, _ := part["thought"].(bool); thought {
			delta = map[string]any{"reasoning_content": text}
		}
		data, _ := json.Marshal(p.frame(map[string]any{
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}},
		}))
		p.pending = append(p.pending, Chunk{Data: data})
	}
	for _, call := range calls {
		data, _ := json.Marshal(p.frame(map[string]any{
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": call["id"], "type": "function", "function": call["function"]}}},
				"finish_reason": nil,
			}},
		}))
		p.pending = append(p.pending, Chunk{Data: data})
	}
	if finish != "" {
		data, _ := json.Marshal(p.frame(map[string]any{
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}},
		}))
		p.pending = append(p.pending, Chunk{Data: data})
		p.finished = true
		p.Status = StatusCompleted
	}
	if usage := usageOf(response["usageMetadata"]); usage != nil {
		chunk := map[string]any{"choices": []any{}, "usage": usage}
		data, _ := json.Marshal(p.frame(chunk))
		p.pending = append(p.pending, Chunk{Data: data, Usage: true})
	}
	return nil
}

// frame stamps the shared id/object/model/created onto a chunk body.
func (p *StreamParser) frame(body map[string]any) map[string]any {
	chunk := map[string]any{
		"id":      p.ID,
		"object":  "chat.completion.chunk",
		"created": p.Created,
		"model":   p.Model,
	}
	for key, value := range body {
		chunk[key] = value
	}
	return chunk
}

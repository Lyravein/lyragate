package translate

import (
	"encoding/json"
	"math"
	"strings"

	"lyragate/internal/thinking"
)

// OpenAI request shapes kept narrow: every field is decoded with its own type so
// a wrong type is rejected before it can reach upstream.

type wireRequest struct {
	Model       json.RawMessage `json:"model"`
	Messages    []wireMessage   `json:"messages"`
	Tools       json.RawMessage `json:"tools"`
	MaxTokens   json.RawMessage `json:"max_tokens"`
	Temperature json.RawMessage `json:"temperature"`
	TopP        json.RawMessage `json:"top_p"`
	TopK        json.RawMessage `json:"top_k"`
	Stop        json.RawMessage `json:"stop"`
}

type wireMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []wireToolCall  `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
	Name       string          `json:"name"`
}

type wireToolCall struct {
	ID       json.RawMessage `json:"id"`
	Type     string          `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wirePart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	ImageURL json.RawMessage `json:"image_url"`
}

// Request is the translated OpenAI request plus the metadata other modules need.
// Thinking is installed by variants through SetThinking; translation itself
// never chooses a thinking level.
type Request struct {
	Model         string
	UpstreamModel string
	Stream        bool
	Upstream      map[string]any
	CallNames     map[string]string
}

const (
	defaultTemperature = 1.0
	defaultTopP        = 0.95
	defaultTopK        = 40
	maxOutputTokens    = 64000
)

// TranslateRequest converts an OpenAI Chat Completions body into the internal
// Cloud Code request. Every failure is a *Error with KindClientError.
func TranslateRequest(body []byte) (*Request, error) {
	var wire wireRequest
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, clientError(msgInvalidJSON)
	}
	model, err := decodeModel(wire.Model)
	if err != nil {
		return nil, err
	}
	stream, err := decodeStream(body)
	if err != nil {
		return nil, err
	}
	if len(wire.Messages) == 0 {
		return nil, clientError(msgEmptyMessages)
	}
	var system []string
	var contents []any
	callNames := map[string]string{}
	toolCallIDs := map[string]bool{}
	for _, msg := range wire.Messages {
		parts, err := messageParts(msg)
		if err != nil {
			return nil, err
		}
		switch msg.Role {
		case "system", "developer":
			system = append(system, texts(parts)...)
		case "user":
			contents = appendContent(contents, "user", parts)
		case "assistant":
			section := parts
			if msg.ToolCalls != nil {
				calls, err := functionCalls(msg, callNames, toolCallIDs)
				if err != nil {
					return nil, err
				}
				section = append(section, calls...)
			}
			contents = appendContent(contents, "model", section)
		case "tool":
			name := callNames[msg.ToolCallID]
			if name == "" {
				name = msg.Name
			}
			if name == "" {
				return nil, clientError(msgUnknownToolCallID)
			}
			responses := textParts(texts(parts))
			if len(responses) == 0 {
				responses = textParts([]string{""})
			}
			contents = appendContent(contents, "user", append(responses, functionResponse(name, textOf(parts))))
		default:
			return nil, clientError(msgUnsupportedRole)
		}
	}
	params, err := generationParameters(wire)
	if err != nil {
		return nil, err
	}
	request := map[string]any{}
	if instruction := systemInstruction(system); instruction != nil {
		request["systemInstruction"] = instruction
	}
	request["contents"] = contents
	config := map[string]any{}
	for key, value := range params {
		config[key] = value
	}
	request["generationConfig"] = config
	declarations, err := toolDeclarations(wire.Tools)
	if err != nil {
		return nil, err
	}
	if len(declarations) > 0 {
		request["tools"] = []any{map[string]any{"functionDeclarations": declarations}}
		request["toolConfig"] = map[string]any{
			"functionCallingConfig": map[string]any{"mode": "VALIDATED"},
		}
	}
	return &Request{Model: model, Stream: stream, Upstream: request, CallNames: callNames}, nil
}

func decodeModel(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var model string
	if json.Unmarshal(raw, &model) != nil {
		return "", clientError("model harus berupa string")
	}
	return model, nil
}

func decodeStream(body []byte) (bool, error) {
	var probe struct {
		Stream json.RawMessage `json:"stream"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return false, clientError(msgInvalidJSON)
	}
	if len(probe.Stream) == 0 || string(probe.Stream) == "null" {
		return false, nil
	}
	var stream bool
	if json.Unmarshal(probe.Stream, &stream) != nil {
		return false, clientError(msgBadStream)
	}
	return stream, nil
}

// messageParts decodes message content into text parts and rejects anything
// multimodal (for example image_url), which phase one does not support.
func messageParts(msg wireMessage) ([]any, error) {
	raw := strings.TrimSpace(string(msg.Content))
	if raw == "" || raw == "null" {
		return nil, nil
	}
	if strings.HasPrefix(raw, `"`) {
		var text string
		if json.Unmarshal(msg.Content, &text) != nil {
			return nil, clientError(msgUnsupportedContent)
		}
		return textParts([]string{text}), nil
	}
	if !strings.HasPrefix(raw, "[") {
		return nil, clientError(msgUnsupportedContent)
	}
	var parts []json.RawMessage
	if json.Unmarshal(msg.Content, &parts) != nil {
		return nil, clientError(msgUnsupportedContent)
	}
	out := make([]any, 0, len(parts))
	for _, rawPart := range parts {
		var part wirePart
		if json.Unmarshal(rawPart, &part) != nil {
			return nil, clientError(msgUnsupportedPart)
		}
		if part.ImageURL != nil || (part.Type != "" && !strings.EqualFold(part.Type, "text")) {
			if part.Type == "image_url" || part.ImageURL != nil {
				return nil, clientError(msgUnsupportedImage)
			}
			return nil, clientError(msgUnsupportedPart)
		}
		out = append(out, textPart(part.Text))
	}
	return out, nil
}

func functionCalls(msg wireMessage, callNames map[string]string, toolCallIDs map[string]bool) ([]any, error) {
	out := make([]any, 0, len(msg.ToolCalls))
	for _, call := range msg.ToolCalls {
		id, err := callID(call.ID)
		if err != nil {
			return nil, err
		}
		if call.Function.Name == "" {
			return nil, clientError(msgBadFunctionName)
		}
		args := json.RawMessage(`{}`)
		if trimmed := strings.TrimSpace(call.Function.Arguments); trimmed != "" {
			if !json.Valid([]byte(trimmed)) {
				return nil, clientError(msgBadFunctionArgs)
			}
			args = json.RawMessage(trimmed)
		}
		if id != "" {
			callNames[id] = call.Function.Name
			toolCallIDs[id] = true
		}
		var parsed any
		if json.Unmarshal(args, &parsed) != nil {
			parsed = map[string]any{}
		}
		out = append(out, map[string]any{
			"functionCall": map[string]any{"name": call.Function.Name, "args": parsed},
		})
	}
	return out, nil
}

func callID(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var id string
	if json.Unmarshal(raw, &id) != nil {
		return "", clientError(msgBadToolCallID)
	}
	return id, nil
}

func appendContent(contents []any, role string, parts []any) []any {
	if len(parts) == 0 {
		return contents
	}
	return append(contents, map[string]any{"role": role, "parts": parts})
}

func systemInstruction(text []string) map[string]any {
	joined := strings.Join(nonEmpty(text), "\n\n")
	if joined == "" {
		return nil
	}
	return map[string]any{"parts": []any{textPart(joined)}}
}

func generationParameters(wire wireRequest) (map[string]any, error) {
	params := map[string]any{}
	temperature, err := optionalFloat(wire.Temperature, defaultTemperature, msgBadTemperature)
	if err != nil {
		return nil, err
	}
	topP, err := optionalFloat(wire.TopP, defaultTopP, msgBadTopP)
	if err != nil {
		return nil, err
	}
	topK, err := optionalFloat(wire.TopK, defaultTopK, msgBadTopK)
	if err != nil {
		return nil, err
	}
	if topK != math.Trunc(topK) || topK < 0 {
		return nil, clientError(msgBadTopK)
	}
	params["temperature"] = temperature
	params["topP"] = topP
	params["topK"] = topK
	maxTokens, err := optionalFloat(wire.MaxTokens, 0, msgBadMaxTokens)
	if err != nil {
		return nil, err
	}
	if maxTokens > maxOutputTokens {
		maxTokens = maxOutputTokens
	}
	if maxTokens > 0 {
		params["maxOutputTokens"] = maxTokens
	}
	stop, err := stopSequences(wire.Stop)
	if err != nil {
		return nil, err
	}
	if len(stop) > 0 {
		params["stopSequences"] = stop
	}
	return params, nil
}

func optionalFloat(raw json.RawMessage, fallback float64, message string) (float64, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return fallback, nil
	}
	var value float64
	if json.Unmarshal(raw, &value) != nil {
		return 0, clientError(message)
	}
	return value, nil
}

func stopSequences(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}, nil
	}
	var many []string
	if json.Unmarshal(raw, &many) != nil {
		return nil, clientError("stop harus berupa string atau larik string")
	}
	return many, nil
}

// SetUpstreamModel records the resolved upstream model id on Request without
// placing a model key inside the internal request map (the upstream generate
// envelope carries model at top level, outside request).
func (r *Request) SetUpstreamModel(model string) error {
	if r == nil {
		return clientError(msgEmptyMessages)
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return clientError("model wajib diisi")
	}
	r.UpstreamModel = model
	if r.Upstream != nil {
		delete(r.Upstream, "model")
	}
	return nil
}

// SetThinking installs the thinking configuration variants resolved. It only
// touches generationConfig.thinkingConfig and changes no other parameter.
func (r *Request) SetThinking(config thinking.Config) error {
	if config.Level == "" {
		return nil
	}
	if r == nil {
		return clientError(msgEmptyMessages)
	}
	upstream, ok := r.Upstream["generationConfig"].(map[string]any)
	if !ok {
		upstream = map[string]any{}
		r.Upstream["generationConfig"] = upstream
	}
	tc := map[string]any{"includeThoughts": true}
	if config.Budget > 0 {
		tc["thinkingBudget"] = config.Budget
	} else if isGeminiModel(r.targetModel()) {
		if level := geminiThinkingLevel(config.Level); level != "" {
			tc["thinkingLevel"] = level
		}
	}
	upstream["thinkingConfig"] = tc
	return nil
}

func geminiThinkingLevel(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "minimal":
		return "MINIMAL"
	case "low":
		return "LOW"
	case "medium":
		return "MEDIUM"
	case "high", "xhigh":
		return "HIGH"
	default:
		return ""
	}
}

func (r *Request) targetModel() string {
	if r == nil {
		return ""
	}
	if strings.TrimSpace(r.UpstreamModel) != "" {
		return r.UpstreamModel
	}
	return r.Model
}

func isGeminiModel(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(lower, "gemini") || strings.HasPrefix(lower, "models/gemini") || strings.Contains(lower, "_gemini_")
}

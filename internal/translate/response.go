package translate

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
)

const finishToolCalls = "tool_calls"

// TranslateResponse converts a Cloud Code generate response (the open
// "response" object) into an OpenAI chat.completion document, echoing the
// client's model exactly. thoughtSignature is never forwarded.
func TranslateResponse(body []byte, model string) ([]byte, error) {
	var response map[string]any
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, clientError(msgInvalidJSON)
	}
	if opened, ok := response["response"].(map[string]any); ok {
		response = opened
	}
	choices, err := contentChoices(response["candidates"])
	if err != nil {
		return nil, err
	}
	if len(choices) == 0 {
		choices = []any{map[string]any{
			"index": 0, "message": map[string]any{"role": "assistant", "content": ""}, "finish_reason": "stop",
		}}
	}
	completion := map[string]any{
		"id":      completionID(),
		"object":  "chat.completion",
		"model":   model,
		"choices": choices,
	}
	if usage := usageOf(response["usageMetadata"]); usage != nil {
		completion["usage"] = usage
	}
	return json.Marshal(completion)
}

// contentChoices maps candidates to OpenAI choices. Text goes into content in
// order, thought text into reasoning_content, and function calls into a single
// "tool_calls" message shape (per OpenAI, tool_calls lives on the message).
func contentChoices(candidates any) ([]any, error) {
	list, _ := candidates.([]any)
	out := make([]any, 0, len(list))
	var pendingCalls []any
	for index, candidate := range list {
		candidateObj, ok := candidate.(map[string]any)
		if !ok {
			continue
		}
		var content strings.Builder
		var reasoning strings.Builder
		for _, part := range partsOf(candidateObj) {
			text, _ := part["text"].(string)
			if thought, _ := part["thought"].(bool); thought {
				reasoning.WriteString(text)
			} else {
				content.WriteString(text)
			}
			if call := part["functionCall"]; call != nil {
				pendingCalls = append(pendingCalls, toolCall(call))
			}
		}
		finishReason, _ := candidateObj["finishReason"].(string)
		message := map[string]any{"role": "assistant", "content": content.String()}
		if reasoning.Len() > 0 {
			message["reasoning_content"] = reasoning.String()
		}
		out = append(out, map[string]any{"index": index, "message": message, "finish_reason": finishReasonOf(finishReason)})
	}
	if len(pendingCalls) > 0 && len(out) > 0 {
		last := out[len(out)-1].(map[string]any)
		message := last["message"].(map[string]any)
		message["tool_calls"] = append([]any(nil), pendingCalls...)
		message["content"] = nil
		last["finish_reason"] = finishToolCalls
	}
	return out, nil
}

// partsOf returns content parts with every thoughtSignature removed, including
// nested objects (function-call args, for example).
func partsOf(candidate map[string]any) []map[string]any {
	content, _ := candidate["content"].(map[string]any)
	if content == nil {
		return nil
	}
	list, _ := content["parts"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		part, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if clean, ok := stripSignatures(part).(map[string]any); ok {
			out = append(out, clean)
		}
	}
	return out
}

func stripSignatures(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			if key == "thoughtSignature" {
				continue
			}
			out[key] = stripSignatures(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = stripSignatures(item)
		}
		return out
	default:
		return value
	}
}

func toolCall(call any) map[string]any {
	object, _ := call.(map[string]any)
	name, _ := object["name"].(string)
	args := "{}"
	if value, ok := object["args"]; ok {
		if encoded, err := json.Marshal(value); err == nil {
			args = string(encoded)
		}
	}
	return map[string]any{
		"id":       clientToolCallID(),
		"type":     "function",
		"function": map[string]any{"name": name, "arguments": args},
	}
}

// clientToolCallID is "call_" plus 24 lowercase hex characters (12 random bytes).
func clientToolCallID() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "call_000000000000000000000000"
	}
	return "call_" + hex.EncodeToString(buf[:])
}

func finishReasonOf(upstream string) string {
	switch upstream {
	case "MAX_TOKENS":
		return "length"
	case "SAFETY", "RECITATION":
		return "content_filter"
	default:
		return "stop"
	}
}

// usageOf maps promptTokenCount, candidatesTokenCount + thoughtsTokenCount, and
// thoughtsTokenCount into reasoning_tokens.
func usageOf(value any) map[string]any {
	metadata, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	prompt := intOf(metadata["promptTokenCount"])
	candidates := intOf(metadata["candidatesTokenCount"])
	thoughts := intOf(metadata["thoughtsTokenCount"])
	total := intOf(metadata["totalTokenCount"])
	if total == 0 {
		total = prompt + candidates + thoughts
	}
	return map[string]any{
		"prompt_tokens":     prompt,
		"completion_tokens": candidates + thoughts,
		"total_tokens":      total,
		"completion_tokens_details": map[string]any{
			"reasoning_tokens": thoughts,
		},
	}
}

func intOf(value any) int {
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case int:
		return typed
	case json.Number:
		if parsed, err := typed.Int64(); err == nil {
			return int(parsed)
		}
	}
	return 0
}

func completionID() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "chatcmpl-000000000000000000000000"
	}
	return "chatcmpl-" + hex.EncodeToString(buf[:])
}

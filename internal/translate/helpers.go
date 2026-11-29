package translate

import "strings"

func textPart(text string) map[string]any { return map[string]any{"text": text} }

func textParts(texts []string) []any {
	out := make([]any, 0, len(texts))
	for _, text := range texts {
		out = append(out, textPart(text))
	}
	return out
}

func functionResponse(name, response string) map[string]any {
	return map[string]any{
		"functionResponse": map[string]any{
			"name":     name,
			"response": map[string]any{"content": response},
		},
	}
}

// texts returns the text of every part, skipping non-text parts (function
// calls/responses are carried separately by the caller).
func texts(parts []any) []string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		object, ok := part.(map[string]any)
		if !ok {
			continue
		}
		if text, ok := object["text"].(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// textOf joins all text parts, used as the function response body.
func textOf(parts []any) string {
	return strings.Join(texts(parts), "\n")
}

func nonEmpty(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			out = append(out, value)
		}
	}
	return out
}

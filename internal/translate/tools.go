package translate

import (
	"encoding/json"
	"strings"
)

// toolDeclarations converts OpenAI function tools into Cloud Code
// functionDeclarations with recursively normalized parameter schemas.
func toolDeclarations(raw json.RawMessage) ([]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var tools []struct {
		Type     string `json:"type"`
		Function *struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &tools) != nil {
		return nil, clientError(msgBadTools)
	}
	out := make([]any, 0, len(tools))
	for _, tool := range tools {
		if tool.Function == nil || strings.TrimSpace(tool.Function.Name) == "" {
			return nil, clientError(msgBadToolFunction)
		}
		declaration := map[string]any{"name": tool.Function.Name}
		if tool.Function.Description != "" {
			declaration["description"] = tool.Function.Description
		}
		schema, err := normalizeSchema(tool.Function.Parameters)
		if err != nil {
			return nil, err
		}
		if schema != nil {
			declaration["parameters"] = schema
		}
		out = append(out, declaration)
	}
	return out, nil
}

// normalizeSchema walks objects, properties, items and required arrays. It drops
// keywords Cloud Code rejects (title, additionalProperties) and promotes a
// single-type array into a string type with format enum.
func normalizeSchema(raw json.RawMessage) (any, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var decoded any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return nil, clientError(msgBadToolFunction)
	}
	return normalizeValue(decoded)
}

func normalizeValue(value any) (any, error) {
	switch typed := value.(type) {
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			normalized, err := normalizeValue(item)
			if err != nil {
				return nil, err
			}
			out[i] = normalized
		}
		return out, nil
	case map[string]any:
		return normalizeObject(typed)
	default:
		return value, nil
	}
}

func normalizeObject(object map[string]any) (any, error) {
	out := make(map[string]any, len(object))
	_, hasEnum := object["enum"]
	for key, value := range object {
		switch key {
		case "$schema", "$id", "$defs", "definitions", "title", "additionalProperties",
			"propertyNames", "default", "examples", "exclusiveMinimum", "exclusiveMaximum",
			"minLength", "maxLength", "pattern":
			continue
		case "const":
			if !hasEnum {
				normalized, err := normalizeValue(value)
				if err != nil {
					return nil, err
				}
				out["enum"] = []any{normalized}
			}
			continue
		case "properties":
			if props, ok := value.(map[string]any); ok {
				normalizedProps := make(map[string]any, len(props))
				for propName, propSchema := range props {
					normalized, err := normalizeValue(propSchema)
					if err != nil {
						return nil, err
					}
					normalizedProps[propName] = normalized
				}
				out[key] = normalizedProps
				continue
			}
			normalized, err := normalizeValue(value)
			if err != nil {
				return nil, err
			}
			out[key] = normalized
		case "type":
			if list, ok := value.([]any); ok {
				nullable := false
				picked := ""
				for _, entry := range list {
					s, ok := entry.(string)
					if !ok {
						continue
					}
					s = strings.TrimSpace(s)
					if s == "null" {
						nullable = true
						continue
					}
					if s != "" && picked == "" {
						picked = s
					}
				}
				if picked == "" {
					picked = "string"
				}
				out[key] = picked
				if nullable {
					out["nullable"] = true
				}
				continue
			}
			out[key] = value
		default:
			normalized, err := normalizeValue(value)
			if err != nil {
				return nil, err
			}
			out[key] = normalized
		}
	}
	if _, hasItems := out["items"]; !hasItems && out["type"] == "array" {
		out["items"] = map[string]any{"type": "string"}
	}
	return out, nil
}

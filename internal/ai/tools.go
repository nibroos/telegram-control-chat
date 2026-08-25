package ai

import (
	"encoding/json"
	"fmt"
	"strings"

	"telegram-pc-ai/internal/catalog"
)

// BuildTools converts catalog definitions into the gateway's tool schema.
func BuildTools(defs []*catalog.Definition) []Tool {
	out := make([]Tool, 0, len(defs))
	for _, def := range defs {
		out = append(out, Tool{
			Type: "function",
			Function: ToolFunction{
				Name:        def.Name,
				Description: def.Description,
				Parameters:  map[string]any(def.Schema),
			},
		})
	}
	return out
}

// ParseArguments decodes a model-supplied argument string.
//
// Models occasionally emit an empty string, "null", or arguments wrapped in
// markdown fences. Those are normalised here rather than surfacing to the user
// as an unexplained failure; anything else is a real error.
func ParseArguments(raw string) (json.RawMessage, error) {
	trimmed := trimFence(raw)
	if trimmed == "" || trimmed == "null" {
		return json.RawMessage(`{}`), nil
	}
	var probe any
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return nil, fmt.Errorf("the model produced arguments that are not valid JSON: %w", err)
	}
	if _, ok := probe.(map[string]any); !ok {
		return nil, fmt.Errorf("tool arguments must be a JSON object")
	}
	return json.RawMessage(trimmed), nil
}

// trimFence strips a markdown code fence some models wrap JSON in.
func trimFence(s string) string {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "```") {
		return t
	}
	t = strings.TrimPrefix(t, "```")
	if end := strings.LastIndex(t, "```"); end >= 0 {
		t = t[:end]
	}
	// Drop a language tag such as "json" on the opening line.
	if nl := strings.IndexByte(t, '\n'); nl >= 0 && !strings.ContainsAny(t[:nl], "{[") {
		t = t[nl+1:]
	}
	return strings.TrimSpace(t)
}

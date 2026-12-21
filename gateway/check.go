package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
)

// A checked answer is one a small model gave and code could verify. This catches answers that are
// broken, such as a call to a tool that does not exist. It cannot tell whether a valid call is wise.

type toolSpec struct {
	Function struct {
		Name       string `json:"name"`
		Parameters schema `json:"parameters"`
	} `json:"function"`
}

// schema is the part of JSON Schema that tool definitions use in practice. Anything else is accepted.
type schema struct {
	Type       json.RawMessage   `json:"type"`
	Properties map[string]schema `json:"properties"`
	Required   []string          `json:"required"`
	Items      *schema           `json:"items"`
	Enum       []any             `json:"enum"`
}

type completion struct {
	Choices []struct {
		Message struct {
			Content   *string `json:"content"`
			ToolCalls []struct {
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage usage `json:"usage"`
}

// problem says why an answer cannot be used, or returns an empty string.
func problem(answer completion, tools []toolSpec) string {
	if len(answer.Choices) == 0 {
		return "no answer"
	}
	c := answer.Choices[0]
	if c.FinishReason == "length" {
		return "answer cut off"
	}
	if len(c.Message.ToolCalls) == 0 {
		if c.Message.Content == nil || len(bytes.TrimSpace([]byte(*c.Message.Content))) == 0 {
			return "empty answer"
		}
		return ""
	}
	for _, call := range c.Message.ToolCalls {
		i := slices.IndexFunc(tools, func(t toolSpec) bool { return t.Function.Name == call.Function.Name })
		if i < 0 {
			return "unknown tool"
		}
		var args map[string]any
		if json.Unmarshal([]byte(call.Function.Arguments), &args) != nil || args == nil {
			return "arguments are not a JSON object"
		}
		if p := tools[i].Function.Parameters.violation(args, "arguments"); p != "" {
			return p
		}
	}
	return ""
}

func (s schema) violation(v any, at string) string {
	if len(s.Enum) > 0 && !slices.Contains(s.Enum, v) {
		return at + ": not an allowed value"
	}
	if !s.allows(v) {
		return at + ": wrong type"
	}
	switch v := v.(type) {
	case map[string]any:
		for _, name := range s.Required {
			if _, ok := v[name]; !ok {
				return fmt.Sprintf("%s: %s is missing", at, name)
			}
		}
		for name, value := range v {
			p, known := s.Properties[name]
			if !known {
				if len(s.Properties) > 0 {
					return fmt.Sprintf("%s: %s is not a parameter", at, name)
				}
				continue
			}
			if bad := p.violation(value, at+"."+name); bad != "" {
				return bad
			}
		}
	case []any:
		if s.Items != nil {
			for i, item := range v {
				if bad := s.Items.violation(item, fmt.Sprintf("%s[%d]", at, i)); bad != "" {
					return bad
				}
			}
		}
	}
	return ""
}

func (s schema) allows(v any) bool {
	var one string
	var many []string
	if json.Unmarshal(s.Type, &one) == nil {
		many = []string{one}
	} else if json.Unmarshal(s.Type, &many) != nil {
		return true // no type given
	}
	return slices.ContainsFunc(many, func(t string) bool {
		switch v := v.(type) {
		case string:
			return t == "string"
		case bool:
			return t == "boolean"
		case nil:
			return t == "null"
		case float64:
			return t == "number" || t == "integer" && v == math.Trunc(v)
		case []any:
			return t == "array"
		default:
			return t == "object"
		}
	})
}

// asStream turns a whole answer into server-sent events, for a client that asked for a stream.
func asStream(raw []byte, wantUsage bool) ([]byte, error) {
	var answer map[string]json.RawMessage
	var choices []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(answer["choices"], &choices); err != nil {
		return nil, err
	}
	for _, c := range choices {
		var message map[string]json.RawMessage
		var calls []map[string]json.RawMessage
		if err := json.Unmarshal(c["message"], &message); err != nil {
			return nil, err
		}
		if json.Unmarshal(message["tool_calls"], &calls) == nil && len(calls) > 0 {
			for i := range calls { // a streamed tool call carries its position
				calls[i]["index"] = fmt.Appendf(nil, "%d", i)
			}
			message["tool_calls"], _ = json.Marshal(calls)
		}
		c["delta"], _ = json.Marshal(message)
		delete(c, "message")
	}
	used := answer["usage"]
	delete(answer, "usage")
	answer["object"] = json.RawMessage(`"chat.completion.chunk"`)
	var out bytes.Buffer
	event := func(choices any) {
		answer["choices"], _ = json.Marshal(choices)
		chunk, _ := json.Marshal(answer)
		fmt.Fprintf(&out, "data: %s\n\n", chunk)
	}
	event(choices)
	if wantUsage && used != nil {
		answer["usage"] = used
		event([]any{})
	}
	out.WriteString("data: [DONE]\n\n")
	return out.Bytes(), nil
}

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Some OpenAI models only reason and use tools together through the Responses API. An upstream with
// `api: responses` is spoken to in that format, while clients go on using chat completions.
//
// Answers are read whole. A client that asked for a stream gets one, but only once the answer is done.

const (
	apiChat      = "chat"
	apiResponses = "responses"
)

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []chatToolCall  `json:"tool_calls"`
}

type chatToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// text reads message content, which is a string or a list of parts.
func text(content json.RawMessage) (string, error) {
	if len(content) == 0 || string(content) == "null" {
		return "", nil
	}
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(content, &parts); err != nil {
		return "", errors.New("message content must be text")
	}
	var out strings.Builder
	for _, p := range parts {
		if p.Type != "text" {
			return "", fmt.Errorf("message content of type %q is not supported by this model's API", p.Type)
		}
		out.WriteString(p.Text)
	}
	return out.String(), nil
}

// toResponses translates a chat request. A field it does not know is an error: dropping it silently
// would change what the client asked for.
func toResponses(fields map[string]json.RawMessage) (map[string]any, error) {
	out := map[string]any{"store": false}
	for name, value := range fields {
		switch name {
		case "model", "temperature", "top_p", "parallel_tool_calls", "metadata", "service_tier":
			out[name] = value
		case "max_tokens", "max_completion_tokens":
			out["max_output_tokens"] = value
		case "reasoning_effort":
			out["reasoning"] = map[string]any{"effort": value}
		case "messages":
			input, err := toInput(value)
			if err != nil {
				return nil, err
			}
			out["input"] = input
		case "tools":
			tools, err := toTools(value)
			if err != nil {
				return nil, err
			}
			out["tools"] = tools
		case "tool_choice":
			var named struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if json.Unmarshal(value, &named) == nil && named.Function.Name != "" {
				out[name] = map[string]string{"type": "function", "name": named.Function.Name}
			} else {
				out[name] = value
			}
		case "stream", "stream_options", "user":
		case "n":
			if string(value) != "1" {
				return nil, errors.New("only one answer per request is supported by this model's API")
			}
		default:
			return nil, fmt.Errorf("the field %q is not supported by this model's API", name)
		}
	}
	return out, nil
}

func toInput(raw json.RawMessage) ([]any, error) {
	var messages []chatMessage
	if err := json.Unmarshal(raw, &messages); err != nil {
		return nil, errors.New("messages must be a list of messages")
	}
	input := []any{}
	for _, m := range messages {
		content, err := text(m.Content)
		if err != nil {
			return nil, err
		}
		if m.Role == "tool" {
			input = append(input, map[string]string{"type": "function_call_output", "call_id": m.ToolCallID, "output": content})
			continue
		}
		if content != "" || len(m.ToolCalls) == 0 {
			input = append(input, map[string]string{"role": m.Role, "content": content})
		}
		for _, c := range m.ToolCalls {
			input = append(input, map[string]string{"type": "function_call", "call_id": c.ID, "name": c.Function.Name, "arguments": c.Function.Arguments})
		}
	}
	return input, nil
}

func toTools(raw json.RawMessage) ([]any, error) {
	var tools []struct {
		Type     string                     `json:"type"`
		Function map[string]json.RawMessage `json:"function"`
	}
	if err := json.Unmarshal(raw, &tools); err != nil {
		return nil, errors.New("tools must be a list of tools")
	}
	out := []any{}
	for _, t := range tools {
		if t.Type != "function" {
			return nil, fmt.Errorf("tools of type %q are not supported", t.Type)
		}
		tool := map[string]any{"type": "function", "strict": false} // chat's default; here it would be true
		for k, v := range t.Function {
			tool[k] = v
		}
		out = append(out, tool)
	}
	return out, nil
}

// fromResponses translates the answer back.
func fromResponses(raw []byte) ([]byte, error) {
	var r struct {
		ID        string `json:"id"`
		CreatedAt int64  `json:"created_at"`
		Model     string `json:"model"`
		Status    string `json:"status"`
		Output    []struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Text    string `json:"text"`
				Refusal string `json:"refusal"`
			} `json:"content"`
		} `json:"output"`
		Usage struct {
			Input        int `json:"input_tokens"`
			Output       int `json:"output_tokens"`
			InputDetails struct {
				Cached int `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	if r.Status != "completed" && r.Status != "incomplete" {
		return nil, fmt.Errorf("the answer ended with status %q", r.Status)
	}
	var said strings.Builder
	calls := []chatToolCall{}
	for _, item := range r.Output {
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				said.WriteString(part.Text + part.Refusal)
			}
		case "function_call":
			c := chatToolCall{ID: item.CallID, Type: "function"}
			c.Function.Name, c.Function.Arguments = item.Name, item.Arguments
			calls = append(calls, c)
		}
	}
	message := map[string]any{"role": "assistant", "content": nil}
	if said.Len() > 0 {
		message["content"] = said.String()
	}
	finish := "stop"
	if len(calls) > 0 {
		message["tool_calls"], finish = calls, "tool_calls"
	}
	if r.Status == "incomplete" {
		finish = "length"
	}
	return json.Marshal(map[string]any{
		"id": r.ID, "object": "chat.completion", "created": r.CreatedAt, "model": r.Model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
		"usage": map[string]any{
			"prompt_tokens": r.Usage.Input, "completion_tokens": r.Usage.Output, "total_tokens": r.Usage.Input + r.Usage.Output,
			"prompt_tokens_details": map[string]int{"cached_tokens": r.Usage.InputDetails.Cached},
		},
	})
}

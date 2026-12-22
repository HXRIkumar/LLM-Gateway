package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const conversation = `{"model":"m","reasoning_effort":"none","top_k":20,"max_tokens":50,"messages":[
	{"role":"system","content":"Be exact."},
	{"role":"user","content":[{"type":"text","text":"Cancel W1"}]},
	{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"cancel","arguments":"{\"order_id\":\"W1\"}"}}]},
	{"role":"tool","tool_call_id":"c1","content":"done"}],"tools":` + toolList + `}`

func responsesGateway(t *testing.T, answer string, got *map[string]any) func(body string) (*http.Response, string) {
	g, s := newGateway(t, Tenant{}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("asked %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(got)
		fmt.Fprint(w, answer)
	})
	u := g.cfg.Upstreams["u0"]
	u.API = apiResponses
	g.cfg.Upstreams["u0"] = u
	g.cfg.Models["m"].Targets[0].Params = map[string]any{"reasoning_effort": "low", "top_k": nil}
	return func(body string) (*http.Response, string) { return post(t, s, testKey, body) }
}

func TestAConversationIsTranslatedBothWays(t *testing.T) {
	var got map[string]any
	ask := responsesGateway(t, `{"id":"r1","status":"completed","output":[{"type":"reasoning"},
		{"type":"function_call","call_id":"c2","name":"cancel","arguments":"{\"order_id\":\"W2\"}"}],
		"usage":{"input_tokens":100,"output_tokens":20,"input_tokens_details":{"cached_tokens":60}}}`, &got)
	_, body := ask(conversation)

	want := []any{
		map[string]any{"role": "system", "content": "Be exact."},
		map[string]any{"role": "user", "content": "Cancel W1"},
		map[string]any{"type": "function_call", "call_id": "c1", "name": "cancel", "arguments": `{"order_id":"W1"}`},
		map[string]any{"type": "function_call_output", "call_id": "c1", "output": "done"},
	}
	if !reflect.DeepEqual(got["input"], want) {
		t.Errorf("input %v", got["input"])
	}
	if !reflect.DeepEqual(got["reasoning"], map[string]any{"effort": "low"}) || got["max_output_tokens"] != 50.0 {
		t.Errorf("settings %v %v", got["reasoning"], got["max_output_tokens"])
	}
	tool := got["tools"].([]any)[0].(map[string]any)
	if tool["name"] != "cancel" || tool["strict"] != false || tool["function"] != nil {
		t.Errorf("tool %v", tool)
	}

	var answer completion
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatal(err)
	}
	call := answer.Choices[0].Message.ToolCalls[0].Function
	if call.Name != "cancel" || call.Arguments != `{"order_id":"W2"}` || answer.Choices[0].FinishReason != "tool_calls" {
		t.Errorf("answer %s", body)
	}
	if answer.Usage.PromptTokens != 100 || answer.Usage.CompletionTokens != 20 || answer.Usage.Details.CachedTokens != 60 {
		t.Errorf("usage %+v", answer.Usage)
	}
}

func TestATranslatedAnswerCanBeStreamed(t *testing.T) {
	var got map[string]any
	ask := responsesGateway(t, `{"id":"r1","status":"incomplete","output":[{"type":"message","content":[{"type":"output_text","text":"Hello"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`, &got)
	_, body := ask(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if !strings.Contains(body, `"content":"Hello"`) || !strings.Contains(body, `"finish_reason":"length"`) || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("got %s", body)
	}
}

func TestWhatCannotBeTranslatedIsRefusedNotDropped(t *testing.T) {
	var got map[string]any
	ask := responsesGateway(t, `{}`, &got)
	resp, body := ask(`{"model":"m","logit_bias":{"1":5},"messages":[]}`)
	if resp.StatusCode != 400 || !strings.Contains(body, "logit_bias") || got != nil {
		t.Fatalf("status %d, body %s, upstream got %v", resp.StatusCode, body, got)
	}
}

package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const toolList = `[{"type":"function","function":{"name":"cancel","parameters":{"type":"object","required":["order_id"],"properties":{
	"order_id":{"type":"string"},"reason":{"type":"string","enum":["mistake","unwanted"]},"items":{"type":"array","items":{"type":"integer"}}}}}}]`

func callAnswer(name, args string) string {
	return fmt.Sprintf(`{"id":"1","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":%q,"arguments":%q}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":10}}`, name, args)
}

func cascade(t *testing.T, small string) (*Gateway, func(body string) (*http.Response, string)) {
	g, s := newGateway(t, Tenant{},
		func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, small) },
		func(w http.ResponseWriter, _ *http.Request) { answer(w, 10, 10) })
	g.cfg.Models["m"].Targets[0].Check = true
	return g, func(body string) (*http.Response, string) { return post(t, s, testKey, body) }
}

func TestSmallModelAnswers(t *testing.T) {
	for name, c := range map[string]struct{ answer, reason string }{
		"valid call":           {callAnswer("cancel", `{"order_id":"W1","reason":"mistake","items":[1,2]}`), ""},
		"plain reply":          {`{"choices":[{"message":{"content":"Which order?"},"finish_reason":"stop"}]}`, ""},
		"unknown tool":         {callAnswer("refund", `{}`), "unknown tool"},
		"broken arguments":     {callAnswer("cancel", `{"order_id":`), "arguments are not a JSON object"},
		"missing argument":     {callAnswer("cancel", `{"reason":"mistake"}`), "arguments: order_id is missing"},
		"invented argument":    {callAnswer("cancel", `{"order_id":"W1","force":true}`), "arguments: force is not a parameter"},
		"wrong type":           {callAnswer("cancel", `{"order_id":7}`), "arguments.order_id: wrong type"},
		"value not allowed":    {callAnswer("cancel", `{"order_id":"W1","reason":"bored"}`), "arguments.reason: not an allowed value"},
		"wrong type in a list": {callAnswer("cancel", `{"order_id":"W1","items":[1.5]}`), "arguments.items[0]: wrong type"},
		"empty answer":         {`{"choices":[{"message":{"content":" "},"finish_reason":"stop"}]}`, "empty answer"},
		"cut off":              {`{"choices":[{"message":{"content":"I will"},"finish_reason":"length"}]}`, "answer cut off"},
		"not JSON":             {`<html>`, "unreadable answer"},
	} {
		t.Run(name, func(t *testing.T) {
			_, ask := cascade(t, c.answer)
			resp, _ := ask(`{"model":"m","tools":` + toolList + `}`)
			want := "u0"
			if c.reason != "" {
				want = "u1"
			}
			if got := resp.Header.Get("X-Conduit-Escalated"); got != c.reason || resp.Header.Get("X-Conduit-Upstream") != want {
				t.Fatalf("answered by %s, escalated because of %q", resp.Header.Get("X-Conduit-Upstream"), got)
			}
		})
	}
}

func TestARejectedAnswerIsStillPaidFor(t *testing.T) {
	g, ask := cascade(t, callAnswer("refund", `{}`))
	ask(`{"model":"m","tools":` + toolList + `}`)
	one := (10*1.0 + 10*10) / 1e6
	waitFor(t, func() bool { return g.account().Spent(t.Context()) == one+one })
}

func TestACheckedAnswerCanStillBeStreamed(t *testing.T) {
	_, ask := cascade(t, callAnswer("cancel", `{"order_id":"W1"}`))
	resp, body := ask(`{"model":"m","stream":true,"tools":` + toolList + `}`)
	if resp.Header.Get("Content-Type") != "text/event-stream" || !strings.Contains(body, `"delta":{`) || !strings.Contains(body, `"index":0`) ||
		strings.Contains(body, "usage") || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("got %s", body)
	}
}

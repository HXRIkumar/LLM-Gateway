package main

import (
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
)

func TestEventsAddUpToWhatTheBudgetWasCharged(t *testing.T) {
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, eventTopic))
	if err != nil {
		t.Fatal(err)
	}
	defer cluster.Close()
	events, err := openEvents(strings.Join(cluster.ListenAddrs(), ","))
	if err != nil {
		t.Fatal(err)
	}
	// A cascade whose small model answers badly, so that one request pays for two answers.
	g, _ := newGateway(t, Tenant{BudgetUSD: 1},
		func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(callAnswer("refund", `{}`))) },
		func(w http.ResponseWriter, _ *http.Request) { answer(w, 33, 7) })
	g.cfg.Models["m"].Targets[0].Check = true
	one := NewGateway(g.cfg, NewMemory(), events)
	s := httptest.NewServer(one.Handler())
	defer s.Close()
	for range 5 {
		post(t, s, testKey, `{"model":"m","messages":[{"role":"user","content":"my secret"}],"tools":`+toolList+`}`)
	}
	s.Close() // waits for the handlers, which publish last
	events.Close(t.Context())

	reader, err := kgo.NewClient(kgo.SeedBrokers(cluster.ListenAddrs()...), kgo.ConsumeTopics(eventTopic))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	total, ids := new(big.Rat), map[string]bool{}
	for len(ids) < 5 {
		for _, r := range reader.PollFetches(t.Context()).Records() {
			var e Event
			if err := json.Unmarshal(r.Value, &e); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(r.Value), "secret") || e.Escalated != "unknown tool" || e.Upstream != "u1" || e.InputTokens != 33 {
				t.Errorf("event %s", r.Value)
			}
			usd, _ := new(big.Rat).SetString(e.USD)
			total.Add(total, usd)
			ids[e.ID] = true
		}
	}
	charged, _ := one.account().store.Spent(t.Context(), "acme")
	if want := big.NewRat(charged, 1e9); total.Cmp(want) != 0 {
		t.Fatalf("events add up to $%s, the budget was charged $%s", total.FloatString(9), want.FloatString(9))
	}
}

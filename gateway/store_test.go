package main

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

func redisStore(t *testing.T) (*miniredis.Miniredis, Store) {
	server := miniredis.RunT(t)
	store, err := openStore("redis://" + server.Addr())
	if err != nil {
		t.Fatal(err)
	}
	return server, store
}

func TestStoresAgree(t *testing.T) {
	server, shared := redisStore(t)
	memory := NewMemory()
	now := time.Now()
	server.SetTime(now)
	memory.now = func() time.Time { return now }
	for name, s := range map[string]Store{"memory": memory, "redis": shared} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			charge := func(n int64) bool { ok, err := s.Charge(ctx, "a", n, 100); return ok && err == nil }
			if !charge(60) || charge(41) || !charge(40) {
				t.Error("the budget of 100 was not kept to")
			}
			if err := s.Refund(ctx, "a", 30); err != nil || !charge(30) || charge(1) {
				t.Error("refunded money should be available again, once")
			}
			if ok, _ := s.Charge(ctx, "b", 1_000, 0); !ok {
				t.Error("a budget of 0 means no limit")
			}
			take := func() bool { ok, err := s.TakeRequest(ctx, "a", 2); return ok && err == nil }
			if !take() || !take() || take() {
				t.Error("two requests a minute were allowed")
			}
		})
	}
	now = now.Add(30 * time.Second)
	server.SetTime(now)
	for name, s := range map[string]Store{"memory": memory, "redis": shared} {
		if ok, err := s.TakeRequest(t.Context(), "a", 2); !ok || err != nil {
			t.Errorf("%s: half a minute later one more request is allowed (%v)", name, err)
		}
	}
}

func TestSeveralGatewaysShareOneBudget(t *testing.T) {
	_, store := redisStore(t)
	upstream := func(w http.ResponseWriter, _ *http.Request) { time.Sleep(10 * time.Millisecond); answer(w, 0, 100) } // $0.001
	var gateways []*httptest.Server
	var one *Gateway
	for range 3 {
		g, _ := newGateway(t, Tenant{BudgetUSD: 0.01}, upstream)
		one = NewGateway(g.cfg, store, nil)
		s := httptest.NewServer(one.Handler())
		t.Cleanup(s.Close)
		gateways = append(gateways, s)
	}
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Go(func() {
			if resp, _ := post(t, gateways[i%3], testKey, `{"model":"m","max_tokens":100}`); resp.StatusCode == 200 {
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	if spent := one.account().Spent(t.Context()); spent > 0.01 || ok.Load() == 0 {
		t.Fatalf("%d answers for $%.4f of a $0.01 budget", ok.Load(), spent)
	}
}

func TestMoneyThatCannotBeCountedIsNotSpent(t *testing.T) {
	server, store := redisStore(t)
	var calls atomic.Int32
	g, _ := newGateway(t, Tenant{BudgetUSD: 1, RequestsPerMinute: 10}, func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); answer(w, 1, 1) })
	s := httptest.NewServer(NewGateway(g.cfg, store, nil).Handler())
	defer s.Close()
	server.Close()
	if resp, _ := post(t, s, testKey, `{"model":"m"}`); resp.StatusCode != 503 || calls.Load() != 0 {
		t.Fatalf("status %d after %d upstream calls", resp.StatusCode, calls.Load())
	}
}

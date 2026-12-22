package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "ck-test"

func answer(w http.ResponseWriter, in, out int) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`, in, out)
}

// newGateway puts a gateway in front of the given upstreams, tried in order for the model "m".
func newGateway(t *testing.T, tenant Tenant, upstreams ...http.HandlerFunc) (*Gateway, *httptest.Server) {
	t.Helper()
	tenant.Name, tenant.KeySHA256 = "acme", hashKey(testKey)
	cfg := &Config{Upstreams: map[string]Upstream{}, Models: map[string]Model{}, Tenants: []Tenant{tenant}, Breaker: BreakerConfig{Failures: 3, Cooldown: time.Minute}}
	var targets []Target
	for i, h := range upstreams {
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		name := fmt.Sprintf("u%d", i)
		cfg.Upstreams[name] = Upstream{BaseURL: s.URL + "/v1", HeaderTimeout: 2 * time.Second}
		targets = append(targets, Target{Upstream: name, Model: "real-" + name, InputPrice: 1, CachedPrice: 0.1, OutputPrice: 10})
	}
	cfg.Models["m"] = Model{Targets: targets}
	g := NewGateway(cfg, NewMemory(), nil)
	s := httptest.NewServer(g.Handler())
	t.Cleanup(s.Close)
	return g, s
}

func post(t *testing.T, s *httptest.Server, key, body string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, s.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

func (g *Gateway) account() *Account { return g.accounts[hashKey(testKey)] }

func TestUnknownKeyIsRefusedBeforeAnyUpstreamCall(t *testing.T) {
	var calls atomic.Int32
	_, s := newGateway(t, Tenant{}, func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); answer(w, 1, 1) })
	resp, body := post(t, s, "wrong", `{"model":"m"}`)
	if resp.StatusCode != 401 || !strings.Contains(body, "invalid_api_key") || calls.Load() != 0 {
		t.Fatalf("status %d, %d upstream calls, body %s", resp.StatusCode, calls.Load(), body)
	}
}

func TestOnlyTheModelNameIsRewritten(t *testing.T) {
	var got map[string]any
	_, s := newGateway(t, Tenant{}, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		answer(w, 1, 1)
	})
	post(t, s, testKey, `{"model":"m","messages":[],"some_future_field":{"a":1}}`)
	if got["model"] != "real-u0" || got["some_future_field"] == nil {
		t.Fatalf("upstream received %v", got)
	}
}

func TestFallsBackWhenAnUpstreamFails(t *testing.T) {
	var first atomic.Int32
	_, s := newGateway(t, Tenant{},
		func(w http.ResponseWriter, _ *http.Request) { first.Add(1); w.WriteHeader(503) },
		func(w http.ResponseWriter, _ *http.Request) { answer(w, 1, 1) })
	resp, _ := post(t, s, testKey, `{"model":"m"}`)
	if resp.StatusCode != 200 || resp.Header.Get("X-Conduit-Upstream") != "u1" || first.Load() != attemptsPerRoute {
		t.Fatalf("status %d from %s after %d tries of the first", resp.StatusCode, resp.Header.Get("X-Conduit-Upstream"), first.Load())
	}
}

func TestAClientMistakeIsNotRetriedElsewhere(t *testing.T) {
	var second atomic.Int32
	_, s := newGateway(t, Tenant{},
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(400); fmt.Fprint(w, `{"error":"bad"}`) },
		func(w http.ResponseWriter, _ *http.Request) { second.Add(1); answer(w, 1, 1) })
	resp, body := post(t, s, testKey, `{"model":"m"}`)
	if resp.StatusCode != 400 || body != `{"error":"bad"}` || second.Load() != 0 {
		t.Fatalf("status %d, body %s, %d calls to the second", resp.StatusCode, body, second.Load())
	}
}

func TestAFailingUpstreamIsLeftAlone(t *testing.T) {
	var first atomic.Int32
	_, s := newGateway(t, Tenant{},
		func(w http.ResponseWriter, _ *http.Request) { first.Add(1); w.WriteHeader(500) },
		func(w http.ResponseWriter, _ *http.Request) { answer(w, 1, 1) })
	for range 10 {
		post(t, s, testKey, `{"model":"m"}`)
	}
	if first.Load() != 3 {
		t.Fatalf("the broken upstream was called %d times, the breaker opens after 3", first.Load())
	}
}

const sse = "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n" +
	"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":20}}\n\ndata: [DONE]\n\n"

func TestStreamIsForwardedAndCharged(t *testing.T) {
	g, s := newGateway(t, Tenant{}, func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); !strings.Contains(string(body), `"include_usage":true`) {
			t.Error("usage was not requested")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sse)
	})
	_, body := post(t, s, testKey, `{"model":"m","stream":true}`)
	if want := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\ndata: [DONE]\n\n"; body != want {
		t.Errorf("the client did not ask for the usage chunk. Got:\n%s", body)
	}
	waitFor(t, func() bool { return g.account().Spent(t.Context()) == (100*1+20*10)/1e6 })
	if _, body = post(t, s, testKey, `{"model":"m","stream":true,"stream_options":{"include_usage":true}}`); body != sse {
		t.Errorf("the client asked for the usage chunk. Got:\n%s", body)
	}
}

func TestTheFirstTokenIsNotHeldBack(t *testing.T) {
	release := make(chan struct{})
	_, s := newGateway(t, Tenant{}, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "data: {\"choices\":[1]}\n\n")
		w.(http.Flusher).Flush()
		<-release
	})
	defer close(release)
	req, _ := http.NewRequest(http.MethodPost, s.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	first := make(chan string, 1)
	go func() { buf := make([]byte, 64); n, _ := resp.Body.Read(buf); first <- string(buf[:n]) }()
	select {
	case got := <-first:
		if !strings.HasPrefix(got, "data: ") {
			t.Fatalf("got %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("the first token waited for the rest of the answer")
	}
}

func TestParallelRequestsCannotOverspend(t *testing.T) {
	g, s := newGateway(t, Tenant{BudgetUSD: 0.01}, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
		answer(w, 0, 100) // $0.001
	})
	var ok, refused atomic.Int32
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			resp, _ := post(t, s, testKey, `{"model":"m","max_tokens":100}`)
			switch resp.StatusCode {
			case 200:
				ok.Add(1)
			case 402:
				refused.Add(1)
			}
		})
	}
	wg.Wait()
	if spent := g.account().Spent(t.Context()); spent > 0.01 || ok.Load() == 0 || ok.Load()+refused.Load() != 50 {
		t.Fatalf("spent $%.4f of $0.01: %d answered, %d refused", spent, ok.Load(), refused.Load())
	}
}

func TestAnAnswerCannotBeLongerThanWhatWasReserved(t *testing.T) {
	for name, c := range map[string]struct {
		budget float64
		body   string
		limit  any // what the model is told
	}{
		"no limit asked for, with a budget":    {1, `{"model":"m"}`, float64(defaultMaxOutput)},
		"no limit asked for, without a budget": {0, `{"model":"m"}`, nil},
		"the client's own limit stays":         {1, `{"model":"m","max_completion_tokens":7}`, 7.0},
		"the older name counts too":            {1, `{"model":"m","max_tokens":7}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var got map[string]any
			_, s := newGateway(t, Tenant{BudgetUSD: c.budget}, func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&got)
				answer(w, 1, 1)
			})
			post(t, s, testKey, c.body)
			if got["max_completion_tokens"] != c.limit {
				t.Fatalf("the model was told %v", got["max_completion_tokens"])
			}
		})
	}
}

func TestRequestRateIsLimitedPerTenant(t *testing.T) {
	_, s := newGateway(t, Tenant{RequestsPerMinute: 2}, func(w http.ResponseWriter, _ *http.Request) { answer(w, 1, 1) })
	var last int
	for range 3 {
		resp, _ := post(t, s, testKey, `{"model":"m"}`)
		last = resp.StatusCode
	}
	if last != 429 {
		t.Fatalf("the third request got %d", last)
	}
}

func TestBreakerProbesOnceAfterTheCooldown(t *testing.T) {
	now := time.Now()
	b := NewBreaker(BreakerConfig{Failures: 1, Cooldown: time.Second})
	b.now = func() time.Time { return now }
	b.Failure()
	if b.Allow() {
		t.Fatal("open breaker let a request through")
	}
	now = now.Add(2 * time.Second)
	if !b.Allow() || b.Allow() {
		t.Fatal("exactly one probe should be let through")
	}
	b.Success()
	if !b.Allow() {
		t.Fatal("a successful probe should close the breaker")
	}
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	for range 100 {
		if done() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

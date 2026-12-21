package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// twoServers listens on the same port of two loopback addresses, like two pods of one service.
func twoServers(t *testing.T, handlers ...http.HandlerFunc) (port string) {
	t.Helper()
	for i, h := range handlers {
		address := fmt.Sprintf("127.0.0.%d:%s", i+1, port)
		if i == 0 {
			address = "127.0.0.1:0"
		}
		l, err := net.Listen("tcp", address)
		if err != nil {
			t.Skipf("cannot listen on %s: %v", address, err) // macOS has only 127.0.0.1 by default
		}
		_, port, _ = net.SplitHostPort(l.Addr().String())
		s := &httptest.Server{Listener: l, Config: &http.Server{Handler: h}}
		s.Start()
		t.Cleanup(s.Close)
	}
	return port
}

type fakeServers map[string]func() (*http.Response, error)

func (f fakeServers) RoundTrip(r *http.Request) (*http.Response, error) { return f[r.URL.Hostname()]() }

func balancer(t *testing.T, next http.RoundTripper, addresses *[]string) *Balancer {
	t.Helper()
	b, err := NewBalancer("http://models:8000/v1", next)
	if err != nil {
		t.Fatal(err)
	}
	b.lookup = func(context.Context, string) ([]string, error) { return *addresses, nil }
	return b
}

func ask1(t *testing.T, b *Balancer) *http.Response {
	t.Helper()
	resp, err := b.RoundTrip(httptest.NewRequest(http.MethodPost, "http://models:8000/v1/chat/completions", nil))
	if err != nil {
		return nil
	}
	return resp
}

func TestANewServerGetsWorkAtOnce(t *testing.T) {
	var a, c atomic.Int32
	count := func(n *atomic.Int32) func() (*http.Response, error) {
		return func() (*http.Response, error) {
			n.Add(1)
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		}
	}
	addresses := []string{"a"}
	b := balancer(t, fakeServers{"a": count(&a), "c": count(&c)}, &addresses)
	b.refresh(t.Context())
	for range 4 {
		ask1(t, b) // bodies stay open: four answers are still being written
	}
	addresses = []string{"a", "c"}
	b.refresh(t.Context())
	for range 4 {
		ask1(t, b)
	}
	if a.Load() != 4 || c.Load() != 4 {
		t.Fatalf("a got %d and the new server %d of 8 requests", a.Load(), c.Load())
	}
}

func TestAServerIsFreeOnceItsAnswerIsRead(t *testing.T) {
	ok := func() (*http.Response, error) { return &http.Response{StatusCode: 200, Body: http.NoBody}, nil }
	addresses := []string{"a"}
	b := balancer(t, fakeServers{"a": ok}, &addresses)
	resp := ask1(t, b)
	if n := b.servers["a"].inFlight; n != 1 {
		t.Fatalf("%d in flight while the answer is open", n)
	}
	resp.Body.Close()
	resp.Body.Close() // closing twice is allowed, and counts once
	if n := b.servers["a"].inFlight; n != 0 {
		t.Fatalf("%d in flight after the answer", n)
	}
}

func TestADeadServerIsAvoided(t *testing.T) {
	var dead, alive atomic.Int32
	addresses := []string{"dead", "alive"}
	b := balancer(t, fakeServers{
		"dead": func() (*http.Response, error) { dead.Add(1); return nil, net.ErrClosed },
		"alive": func() (*http.Response, error) {
			alive.Add(1)
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		},
	}, &addresses)
	for range 50 {
		ask1(t, b)
	}
	if dead.Load() > 1 {
		t.Fatalf("the dead server was tried %d times", dead.Load())
	}
}

func TestTheServersKeepTheirNameInTheHostHeader(t *testing.T) {
	var host atomic.Value
	port := twoServers(t, func(_ http.ResponseWriter, r *http.Request) { host.Store(r.Host) })
	b, _ := NewBalancer("http://models:"+port+"/v1", http.DefaultTransport)
	b.lookup = func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }
	u, _ := url.Parse("http://models:" + port + "/v1/models")
	resp, err := b.RoundTrip(&http.Request{Method: http.MethodGet, URL: u, Header: http.Header{}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if host.Load() != "models:"+port {
		t.Fatalf("host %v", host.Load())
	}
}

func TestManyRequestsAtOnceAreSpreadEvenly(t *testing.T) {
	var counts [3]atomic.Int32
	servers, addresses := fakeServers{}, []string{}
	for i := range counts {
		name := fmt.Sprint("s", i)
		addresses = append(addresses, name)
		servers[name] = func() (*http.Response, error) {
			counts[i].Add(1)
			time.Sleep(5 * time.Millisecond)
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		}
	}
	b := balancer(t, servers, &addresses)
	b.refresh(t.Context())
	var wg sync.WaitGroup
	for range 60 {
		wg.Go(func() { ask1(t, b) })
	}
	wg.Wait()
	for i := range counts {
		if n := counts[i].Load(); n != 20 {
			t.Errorf("server %d got %d of 60", i, n)
		}
	}
}

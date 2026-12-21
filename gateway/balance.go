package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// Balancer sends each request to the server with the fewest requests in flight.
//
// A Kubernetes service balances connections, not requests. The gateway keeps its connections open, so
// a server added by autoscaling would get next to nothing. The balancer looks the servers up itself
// (a headless service answers with the address of every pod) and counts what each is working on.
// Answers differ so much in length that taking turns would pile work up on unlucky servers.
type Balancer struct {
	next   http.RoundTripper
	lookup func(ctx context.Context, host string) ([]string, error)
	host   string // the name as configured, for the Host header
	name   string
	port   string

	mu      sync.Mutex
	servers map[string]*server // by address
}

type server struct {
	inFlight  int
	restUntil time.Time // after a failed connection, others are preferred for a moment
}

const (
	lookupEvery = 2 * time.Second
	restFor     = 5 * time.Second
)

func NewBalancer(baseURL string, next http.RoundTripper) (*Balancer, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return &Balancer{next: next, lookup: net.DefaultResolver.LookupHost, host: u.Host, name: u.Hostname(), port: port, servers: map[string]*server{}}, nil
}

// Watch keeps the list of servers current until the context ends.
func (b *Balancer) Watch(ctx context.Context) {
	b.refresh(ctx)
	tick := time.NewTicker(lookupEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			b.refresh(ctx)
		}
	}
}

func (b *Balancer) refresh(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, lookupEvery)
	defer cancel()
	found, err := b.lookup(ctx, b.name)
	if err != nil || len(found) == 0 {
		slog.Warn("servers not looked up, keeping the ones we know", "name", b.name, "error", err)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	current := make(map[string]*server, len(found))
	for _, address := range found {
		if s := b.servers[address]; s != nil {
			current[address] = s
		} else {
			current[address] = &server{}
		}
	}
	b.servers = current // requests running on a server that left keep their own reference to it
}

var errNoServer = errors.New("no server known")

func (b *Balancer) pick() (string, *server, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	var best *server
	var at string
	better := func(s *server) bool {
		if best == nil {
			return true
		}
		if resting, bestResting := s.restUntil.After(now), best.restUntil.After(now); resting != bestResting {
			return bestResting
		}
		return s.inFlight < best.inFlight
	}
	for address, s := range b.servers { // map order is random, which breaks ties fairly
		if better(s) {
			best, at = s, address
		}
	}
	if best == nil {
		return "", nil, errNoServer
	}
	best.inFlight++
	return at, best, nil
}

func (b *Balancer) RoundTrip(r *http.Request) (*http.Response, error) {
	address, s, err := b.pick()
	if errors.Is(err, errNoServer) { // the first lookup may not have happened yet
		b.refresh(r.Context())
		address, s, err = b.pick()
	}
	if err != nil {
		return nil, err
	}
	out := r.Clone(r.Context())
	out.Host = b.host
	out.URL.Host = net.JoinHostPort(address, b.port)
	resp, err := b.next.RoundTrip(out)
	if err != nil {
		b.done(s, r.Context().Err() == nil)
		return nil, err
	}
	resp.Body = &counted{resp.Body, sync.OnceFunc(func() { b.done(s, false) })}
	return resp, nil
}

func (b *Balancer) done(s *server, failed bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s.inFlight--
	if failed {
		s.restUntil = time.Now().Add(restFor)
	}
}

// counted reports when an answer has been read to its end, which is when the server is free again.
type counted struct {
	io.ReadCloser
	done func()
}

func (c *counted) Close() error {
	c.done()
	return c.ReadCloser.Close()
}

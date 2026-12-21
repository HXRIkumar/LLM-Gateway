package main

import (
	"sync"
	"time"
)

// Breaker stops sending requests to an upstream that keeps failing. After the cooldown one request is
// let through as a probe: success closes the breaker, failure opens it for another cooldown.
type Breaker struct {
	cfg BreakerConfig
	now func() time.Time

	mu       sync.Mutex
	failures int
	openedAt time.Time
	open     bool
	probing  bool
}

func NewBreaker(cfg BreakerConfig) *Breaker { return &Breaker{cfg: cfg, now: time.Now} }

func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.open {
		return true
	}
	if b.probing || b.now().Sub(b.openedAt) < b.cfg.Cooldown {
		return false
	}
	b.probing = true
	return true
}

func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures, b.open, b.probing = 0, false, false
}

func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures++
	if b.probing || b.failures >= b.cfg.Failures {
		b.open, b.probing, b.openedAt = true, false, b.now()
	}
}

// Abandon gives a probe back when the request ended without saying anything about the upstream,
// for example because the client went away.
func (b *Breaker) Abandon() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probing = false
}

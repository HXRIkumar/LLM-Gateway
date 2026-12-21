package main

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// Account holds one tenant's budget and request rate.
//
// A request reserves the most it could cost before it is sent, and settles for what it did cost
// afterwards. Checking only what was already spent would let many parallel requests through together,
// each seeing the same remaining budget.
type Account struct {
	Tenant
	now func() time.Time

	mu       sync.Mutex
	spent    float64
	reserved float64
	tokens   float64
	filledAt time.Time
}

func NewAccount(t Tenant) *Account {
	return &Account{Tenant: t, now: time.Now, tokens: t.RequestsPerMinute, filledAt: time.Now()}
}

// TakeRequest is a token bucket that holds one minute of requests.
func (a *Account) TakeRequest() bool {
	if a.RequestsPerMinute <= 0 {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.tokens = min(a.RequestsPerMinute, a.tokens+now.Sub(a.filledAt).Minutes()*a.RequestsPerMinute)
	a.filledAt = now
	if a.tokens < 1 {
		return false
	}
	a.tokens--
	return true
}

func (a *Account) Reserve(usd float64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.BudgetUSD > 0 && a.spent+a.reserved+usd > a.BudgetUSD {
		return false
	}
	a.reserved += usd
	return true
}

func (a *Account) Settle(reserved, actual float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reserved -= reserved
	a.spent += actual
}

func (a *Account) Spent() float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.spent
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

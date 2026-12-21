package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"math"
)

// Account holds one tenant's budget and request rate.
//
// A request reserves the most it could cost before it is sent, and settles for what it did cost
// afterwards. Checking only what was already spent would let many parallel requests through together,
// each seeing the same remaining budget.
type Account struct {
	Tenant
	store Store
}

// Store keeps the counters. Money is counted in whole billionths of a dollar, so that adding and
// subtracting many small amounts does not drift.
type Store interface {
	// TakeRequest is a token bucket that holds one minute of requests.
	TakeRequest(ctx context.Context, tenant string, perMinute float64) (bool, error)
	// Charge adds an amount, unless that would exceed the budget. A budget of 0 means no limit.
	Charge(ctx context.Context, tenant string, nanos, budget int64) (bool, error)
	Refund(ctx context.Context, tenant string, nanos int64) error
	Spent(ctx context.Context, tenant string) (int64, error)
}

func nanos(usd float64) int64 { return int64(math.Ceil(usd * 1e9)) }

func (a *Account) TakeRequest(ctx context.Context) bool {
	if a.RequestsPerMinute <= 0 {
		return true
	}
	ok, err := a.store.TakeRequest(ctx, a.Name, a.RequestsPerMinute)
	if err != nil { // a rate limit protects the servers. Losing it for a while is better than refusing everybody
		slog.Error("rate limit not checked", "tenant", a.Name, "error", err)
		return true
	}
	return ok
}

// Reserve fails when the budget cannot be checked: money that cannot be counted is not spent.
func (a *Account) Reserve(ctx context.Context, usd float64) (bool, error) {
	return a.store.Charge(ctx, a.Name, nanos(usd), nanos(a.BudgetUSD))
}

// Settle returns what was reserved and not used. A gateway that dies before this leaves the whole
// reservation charged, so a crash can only make a tenant spend less than their budget.
func (a *Account) Settle(ctx context.Context, reserved, actual float64) {
	if err := a.store.Refund(ctx, a.Name, nanos(reserved)-nanos(actual)); err != nil {
		slog.Error("reservation not returned", "tenant", a.Name, "usd", reserved-actual, "error", err)
	}
}

func (a *Account) Spent(ctx context.Context) float64 {
	n, err := a.store.Spent(ctx, a.Name)
	if err != nil {
		slog.Error("spending not read", "tenant", a.Name, "error", err)
	}
	return float64(n) / 1e9
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

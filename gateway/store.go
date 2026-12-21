package main

import (
	"context"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

func openStore(redisURL string) (Store, error) {
	if redisURL == "" {
		return NewMemory(), nil
	}
	options, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, err
	}
	return &Redis{redis.NewClient(options)}, nil
}

// Memory is for one gateway, and for tests.
type Memory struct {
	now func() time.Time

	mu      sync.Mutex
	spent   map[string]int64
	buckets map[string]*bucket
}

type bucket struct {
	tokens   float64
	filledAt time.Time
}

func NewMemory() *Memory {
	return &Memory{now: time.Now, spent: map[string]int64{}, buckets: map[string]*bucket{}}
}

func (m *Memory) TakeRequest(_ context.Context, tenant string, perMinute float64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	b := m.buckets[tenant]
	if b == nil {
		b = &bucket{perMinute, now}
		m.buckets[tenant] = b
	}
	b.tokens = min(perMinute, b.tokens+now.Sub(b.filledAt).Minutes()*perMinute)
	b.filledAt = now
	if b.tokens < 1 {
		return false, nil
	}
	b.tokens--
	return true, nil
}

func (m *Memory) Charge(_ context.Context, tenant string, nanos, budget int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if budget > 0 && m.spent[tenant]+nanos > budget {
		return false, nil
	}
	m.spent[tenant] += nanos
	return true, nil
}

func (m *Memory) Refund(_ context.Context, tenant string, nanos int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.spent[tenant] -= nanos
	return nil
}

func (m *Memory) Spent(_ context.Context, tenant string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.spent[tenant], nil
}

// Redis shares the counters between gateways. Each check and its update are one script, because
// between two separate commands another gateway could spend the same money.
type Redis struct{ client *redis.Client }

var charge = redis.NewScript(`
local spent = tonumber(redis.call('GET', KEYS[1]) or '0')
local budget = tonumber(ARGV[2])
if budget > 0 and spent + tonumber(ARGV[1]) > budget then return 0 end
redis.call('INCRBY', KEYS[1], ARGV[1])
return 1`)

// The clock is Redis's own, so gateways with different clocks agree.
var takeRequest = redis.NewScript(`
local t = redis.call('TIME')
local now = tonumber(t[1]) + tonumber(t[2]) / 1e6
local rate = tonumber(ARGV[1])
local b = redis.call('HMGET', KEYS[1], 'tokens', 'at')
local tokens = math.min(rate, (tonumber(b[1]) or rate) + (now - (tonumber(b[2]) or now)) / 60 * rate)
local ok = 0
if tokens >= 1 then tokens = tokens - 1; ok = 1 end
redis.call('HSET', KEYS[1], 'tokens', tostring(tokens), 'at', string.format('%.6f', now))
redis.call('EXPIRE', KEYS[1], 120)
return ok`)

func (r *Redis) TakeRequest(ctx context.Context, tenant string, perMinute float64) (bool, error) {
	return takeRequest.Run(ctx, r.client, []string{"conduit:rate:" + tenant}, perMinute).Bool()
}

func (r *Redis) Charge(ctx context.Context, tenant string, nanos, budget int64) (bool, error) {
	return charge.Run(ctx, r.client, []string{"conduit:spent:" + tenant}, nanos, budget).Bool()
}

func (r *Redis) Refund(ctx context.Context, tenant string, nanos int64) error {
	return r.client.DecrBy(ctx, "conduit:spent:"+tenant, nanos).Err()
}

func (r *Redis) Spent(ctx context.Context, tenant string) (int64, error) {
	n, err := r.client.Get(ctx, "conduit:spent:"+tenant).Int64()
	if err == redis.Nil {
		return 0, nil
	}
	return n, err
}

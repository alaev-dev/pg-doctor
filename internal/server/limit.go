package server

import (
	"sync"

	"golang.org/x/time/rate"
)

const maxLimiterKeys = 10000

type keyedLimiter struct {
	mu    sync.Mutex
	limit rate.Limit
	burst int
	byKey map[string]*rate.Limiter
}

func newKeyedLimiter(perMinute, burst int) *keyedLimiter {
	return &keyedLimiter{
		limit: rate.Limit(float64(perMinute) / 60),
		burst: burst,
		byKey: map[string]*rate.Limiter{},
	}
}

func (k *keyedLimiter) get(key string) *rate.Limiter {
	k.mu.Lock()
	defer k.mu.Unlock()
	if l, ok := k.byKey[key]; ok {
		return l
	}
	if len(k.byKey) >= maxLimiterKeys {
		clear(k.byKey)
	}
	l := rate.NewLimiter(k.limit, k.burst)
	k.byKey[key] = l
	return l
}

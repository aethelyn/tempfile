package main

import (
	"math"
	"sync"
	"time"
)

// rateLimiter is a small in-memory token bucket keyed by client IP.
// A rate <= 0 or burst <= 0 disables limiting.
type rateLimiter struct {
	mu        sync.Mutex
	buckets   map[string]*bucket
	rate      float64 // tokens per second
	burst     float64 // bucket capacity
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

// newRateLimiter allows perMinute requests per minute, with burst capacity equal
// to perMinute (so a client may send a short burst and then refills steadily).
func newRateLimiter(perMinute float64) *rateLimiter {
	return &rateLimiter{
		buckets:   make(map[string]*bucket),
		rate:      perMinute / 60,
		burst:     perMinute,
		lastSweep: time.Now(),
	}
}

// Allow reports whether a request from key is permitted right now.
func (l *rateLimiter) Allow(key string) bool {
	if l == nil || l.rate <= 0 || l.burst <= 0 {
		return true
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	b := l.buckets[key]
	if b == nil {
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	b.tokens = math.Min(l.burst, b.tokens+now.Sub(b.last).Seconds()*l.rate)
	b.last = now

	if now.Sub(l.lastSweep) > time.Minute {
		l.sweep(now)
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// sweep drops buckets that have fully refilled and have been idle for a while.
// Caller must hold l.mu.
func (l *rateLimiter) sweep(now time.Time) {
	l.lastSweep = now
	for k, b := range l.buckets {
		if now.Sub(b.last) > 10*time.Minute && b.tokens >= l.burst-0.001 {
			delete(l.buckets, k)
		}
	}
}

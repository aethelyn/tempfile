package main

import (
	"testing"
	"time"
)

func TestRateLimiterBurstAndRefill(t *testing.T) {
	l := newRateLimiter(60) // 1 token/s, burst 60... use smaller burst by hand
	l.burst = 3
	l.rate = 20 // 1 token per 50ms

	for i := 0; i < 3; i++ {
		if !l.Allow("1.2.3.4") {
			t.Fatalf("request %d should be allowed", i+1)
		}
	}
	if l.Allow("1.2.3.4") {
		t.Fatal("4th immediate request should be limited")
	}
	if !l.Allow("5.6.7.8") {
		t.Fatal("other IP should not be affected")
	}
	time.Sleep(70 * time.Millisecond)
	if !l.Allow("1.2.3.4") {
		t.Fatal("request after refill should be allowed")
	}
}

func TestRateLimiterDisabled(t *testing.T) {
	l := newRateLimiter(0)
	for i := 0; i < 100; i++ {
		if !l.Allow("x") {
			t.Fatal("limiter with rate 0 should allow everything")
		}
	}
	var nilL *rateLimiter
	if !nilL.Allow("x") {
		t.Fatal("nil limiter should allow everything")
	}
}

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRateLimiter(t *testing.T) {
	l := newIPRateLimiter(60) // 60/min = 1/s

	// Burst: the full minute's allowance is available immediately.
	allowed := 0
	for i := 0; i < 60; i++ {
		if l.allow("1.2.3.4") {
			allowed++
		}
	}
	if allowed != 60 {
		t.Fatalf("expected 60 allowed in burst, got %d", allowed)
	}
	if l.allow("1.2.3.4") {
		t.Fatal("expected 61st request to be blocked")
	}

	// Other IPs are unaffected.
	if !l.allow("5.6.7.8") {
		t.Fatal("different IP should not be limited")
	}

	// Refill: after ~1s one more token is available.
	time.Sleep(1100 * time.Millisecond)
	if !l.allow("1.2.3.4") {
		t.Fatal("expected refill after 1s")
	}

	// Idle sweep: a long-idle bucket is dropped.
	l.mu.Lock()
	l.buckets["5.6.7.8"].last = time.Now().Add(-5 * time.Minute)
	l.lastSweep = time.Now().Add(-5 * time.Minute) // force sweep on next allow
	l.mu.Unlock()
	l.allow("1.2.3.4")
	l.mu.Lock()
	_, stillThere := l.buckets["5.6.7.8"]
	l.mu.Unlock()
	if stillThere {
		t.Fatal("expected idle bucket to be swept")
	}
}

func TestRateLimiterDisabled(t *testing.T) {
	l := newIPRateLimiter(0)
	for i := 0; i < 100; i++ {
		if !l.allow("1.2.3.4") {
			t.Fatal("rate 0 must mean unlimited")
		}
	}
}

func TestRequireAuthRateLimit(t *testing.T) {
	lib := newLibrary(t.TempDir(), "opds", "secret", 25, 5)
	req := httptest.NewRequest("GET", "/opds", nil)
	req.SetBasicAuth("opds", "secret")

	var status int
	h := lib.requireAuth(func(w http.ResponseWriter, r *http.Request) {})
	for i := 0; i < 5; i++ {
		rec := httptest.NewRecorder()
		h(rec, req)
		status = rec.Code
	}
	if status != http.StatusOK {
		t.Fatalf("expected 200 after 5 requests, got %d", status)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 6th request, got %d", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header")
	}
}

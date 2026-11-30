// Per-IP token bucket rate limiter for the auth-protected routes.
//
// Dependency-free on purpose ("super simple"): a mutex-guarded map of
// per-client buckets, refilled continuously from a per-minute rate. Idle
// buckets expire lazily during a periodic sweep — no background goroutines,
// no timers.
package main

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// bucket is one client's token balance.
type bucket struct {
	tokens float64
	last   time.Time // last request from this client
}

// ipRateLimiter caps requests per client IP at rate perMinute, with a burst
// of the same size (so a client can use a full minute's allowance at once).
type ipRateLimiter struct {
	mu        sync.Mutex
	rate      float64 // tokens per second
	burst     float64
	lastSweep time.Time
	buckets   map[string]*bucket
}

// newIPRateLimiter returns a limiter allowing perMinute requests per IP.
// A rate <= 0 disables limiting (allow always returns true).
func newIPRateLimiter(perMinute int) *ipRateLimiter {
	if perMinute < 0 {
		perMinute = 0
	}
	return &ipRateLimiter{
		rate:      float64(perMinute) / 60,
		burst:     float64(perMinute),
		lastSweep: time.Now(),
		buckets:   make(map[string]*bucket),
	}
}

// allow reports whether key may proceed; it consumes one token.
func (l *ipRateLimiter) allow(key string) bool {
	if l.rate <= 0 {
		return true // disabled
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	l.sweep(now)

	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	// Refill proportionally to elapsed time, capped at the burst size.
	b.tokens += now.Sub(b.last).Seconds() * l.rate
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.last = now

	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// sweep drops buckets that have been idle for over a minute. Runs at most
// once per minute (cheap: idle maps are typically tiny).
func (l *ipRateLimiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.lastSweep = now
	for k, b := range l.buckets {
		if now.Sub(b.last) > time.Minute {
			delete(l.buckets, k)
		}
	}
}

// clientIP returns the caller's IP, honoring X-Forwarded-For (set by the
// nginx ingress / proxies) and falling back to the socket peer address.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i >= 0 {
			xff = xff[:i] // first hop is the original client
		}
		xff = strings.TrimSpace(xff)
		if host, _, err := net.SplitHostPort(xff); err == nil {
			return host
		}
		if ip := net.ParseIP(xff); ip != nil {
			return ip.String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

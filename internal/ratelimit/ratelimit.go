// Package ratelimit provides in-memory token buckets keyed by string.
// Keys are only held in memory and idle buckets are evicted.
package ratelimit

import (
	"math"
	"sync"
	"time"
)

// Limiter allows up to PerHour events per key, refilling continuously.
type Limiter struct {
	perHour   float64
	now       func() time.Time
	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

// New returns a limiter with burst and hourly rate both set to perHour.
func New(perHour int, now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{perHour: float64(perHour), now: now, buckets: map[string]*bucket{}, lastSweep: now()}
}

// Allow takes one token for key. When none is left it reports how long to wait.
func (l *Limiter) Allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweep(now)

	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.perHour, at: now}
		l.buckets[key] = b
	}
	b.tokens = l.refill(b, now)
	b.at = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	wait := time.Duration((1 - b.tokens) / l.perHour * float64(time.Hour))
	return false, wait
}

// Peek reports whether Allow would succeed, without taking a token or tracking key.
func (l *Limiter) Peek(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		return true, 0
	}
	tokens := l.refill(b, l.now())
	if tokens >= 1 {
		return true, 0
	}
	return false, time.Duration((1 - tokens) / l.perHour * float64(time.Hour))
}

// Len reports how many keys are tracked.
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

func (l *Limiter) refill(b *bucket, now time.Time) float64 {
	elapsed := now.Sub(b.at).Hours()
	return math.Min(l.perHour, b.tokens+elapsed*l.perHour)
}

func (l *Limiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.lastSweep = now
	for k, b := range l.buckets {
		if l.refill(b, now) >= l.perHour {
			delete(l.buckets, k)
		}
	}
}

// RetryAfterSeconds rounds a wait up to whole seconds, at least one.
func RetryAfterSeconds(d time.Duration) int {
	return max(1, int(math.Ceil(d.Seconds())))
}

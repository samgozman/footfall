package ratelimit_test

import (
	"testing"
	"time"

	"github.com/samgozman/footfall/internal/ratelimit"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func TestAllowBurstThenRefill(t *testing.T) {
	c := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	l := ratelimit.New(12, c.now)
	for i := range 12 {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatalf("request %d refused inside the burst", i)
		}
	}
	ok, wait := l.Allow("a")
	if ok || wait != 5*time.Minute {
		t.Fatalf("13th request: ok=%v wait=%v, want refused with 5m", ok, wait)
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("another key must have its own bucket")
	}
	c.t = c.t.Add(5 * time.Minute)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("a token must be back after 5 minutes")
	}
}

func TestPeekDoesNotConsume(t *testing.T) {
	c := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	l := ratelimit.New(1, c.now)
	for range 3 {
		if ok, _ := l.Peek("a"); !ok {
			t.Fatal("peek on a fresh key must allow")
		}
	}
	if l.Len() != 0 {
		t.Fatal("peek must not track keys")
	}
	l.Allow("a")
	if ok, wait := l.Peek("a"); ok || wait != time.Hour {
		t.Fatalf("peek after the burst: ok=%v wait=%v", ok, wait)
	}
}

func TestIdleBucketsAreEvicted(t *testing.T) {
	c := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	l := ratelimit.New(10, c.now)
	l.Allow("a")
	l.Allow("b")
	c.t = c.t.Add(2 * time.Hour)
	l.Allow("c")
	if n := l.Len(); n != 1 {
		t.Fatalf("tracked keys = %d, want 1", n)
	}
}

func TestRetryAfterSeconds(t *testing.T) {
	if got := ratelimit.RetryAfterSeconds(1500 * time.Millisecond); got != 2 {
		t.Errorf("got %d", got)
	}
	if got := ratelimit.RetryAfterSeconds(0); got != 1 {
		t.Errorf("got %d", got)
	}
}

package security

import (
	"sync"
	"time"
)

// Authorizer answers the first question every update must pass: is this
// Telegram user allowed to control the PC at all?
//
// The allow-list is a fixed set of numeric Telegram user IDs. Usernames are
// deliberately not accepted: they can be changed and reused by other people.
type Authorizer struct {
	allowed map[int64]bool
}

// NewAuthorizer builds an authorizer from configured user IDs.
func NewAuthorizer(userIDs []int64) *Authorizer {
	a := &Authorizer{allowed: make(map[int64]bool, len(userIDs))}
	for _, id := range userIDs {
		if id != 0 {
			a.allowed[id] = true
		}
	}
	return a
}

// IsAuthorized reports whether the Telegram user may use the bot.
func (a *Authorizer) IsAuthorized(userID int64) bool {
	return a.allowed[userID]
}

// Count returns how many users are on the allow-list.
func (a *Authorizer) Count() int { return len(a.allowed) }

// RateLimiter is a per-key token bucket. It protects the bot backend from a
// runaway client and, indirectly, the AI gateway from a runaway bot.
type RateLimiter struct {
	mu       sync.Mutex
	buckets  map[int64]*bucket
	capacity float64
	refill   float64 // tokens per second
	now      func() time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

// NewRateLimiter allows `perMinute` events per key per minute, with a burst
// equal to the same number.
func NewRateLimiter(perMinute int) *RateLimiter {
	if perMinute <= 0 {
		perMinute = 30
	}
	return &RateLimiter{
		buckets:  map[int64]*bucket{},
		capacity: float64(perMinute),
		refill:   float64(perMinute) / 60.0,
		now:      time.Now,
	}
}

// Allow consumes one token for the key, reporting whether the caller may
// proceed and, when it may not, how long to wait.
func (r *RateLimiter) Allow(key int64) (bool, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	b, ok := r.buckets[key]
	if !ok {
		b = &bucket{tokens: r.capacity, last: now}
		r.buckets[key] = b
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens = minFloat(r.capacity, b.tokens+elapsed*r.refill)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	need := (1 - b.tokens) / r.refill
	return false, time.Duration(need * float64(time.Second))
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

// AttemptLimiter caps how many times a key may fail a check within a window.
// It backs the pairing-code brute-force guard (specification section 45).
type AttemptLimiter struct {
	mu      sync.Mutex
	max     int
	window  time.Duration
	entries map[int64]*attempts
	now     func() time.Time
}

type attempts struct {
	count int
	first time.Time
}

// NewAttemptLimiter allows max failures per key per window.
func NewAttemptLimiter(max int, window time.Duration) *AttemptLimiter {
	if max <= 0 {
		max = 5
	}
	if window <= 0 {
		window = 15 * time.Minute
	}
	return &AttemptLimiter{max: max, window: window, entries: map[int64]*attempts{}, now: time.Now}
}

// Blocked reports whether the key has exhausted its attempts, and for how long.
func (l *AttemptLimiter) Blocked(key int64) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[key]
	if !ok {
		return false, 0
	}
	if l.now().Sub(e.first) > l.window {
		delete(l.entries, key)
		return false, 0
	}
	if e.count >= l.max {
		return true, l.window - l.now().Sub(e.first)
	}
	return false, 0
}

// Fail records one failed attempt.
func (l *AttemptLimiter) Fail(key int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	e, ok := l.entries[key]
	if !ok || now.Sub(e.first) > l.window {
		l.entries[key] = &attempts{count: 1, first: now}
		return
	}
	e.count++
}

// Reset clears the failure history for a key after a success.
func (l *AttemptLimiter) Reset(key int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, key)
}

package middleware

import (
	"sync"
	"time"
)

// LoginLimiter tracks failed login attempts per key using a sliding time
// window. It is the secondary, coarser layer of login throttling — keyed
// by IP address only (see the login handler), it catches login attempts
// against nonexistent emails (which have no user document to hold the
// primary per-account lockout) and "low-and-slow" credential stuffing
// spread across many different real accounts from one source, each
// individually staying under that account's own lockout threshold.
//
// It is not a gin.HandlerFunc since callers need the result before
// deciding how to proceed, and it resets on backend restart — an accepted
// trade-off for this secondary layer, unlike the durable, MongoDB-backed
// per-account lockout (see services.RecordLoginFailure) which must survive
// restarts since it protects a specific account's integrity.
type LoginLimiter struct {
	mu       sync.Mutex
	attempts map[string][]time.Time
	max      int
	window   time.Duration
}

// NewLoginLimiter builds a limiter allowing at most max failures within the
// trailing window, per key.
func NewLoginLimiter(max int, window time.Duration) *LoginLimiter {
	return &LoginLimiter{
		attempts: make(map[string][]time.Time),
		max:      max,
		window:   window,
	}
}

// Allow reports whether key is currently under the failure cap. It must be
// checked before attempting a login, since once a key is at the cap even a
// correct password is rejected until the window slides clear or Reset is
// called.
func (l *LoginLimiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.prune(key)
	return len(l.attempts[key]) < l.max
}

// RecordFailure records a failed login attempt for key.
func (l *LoginLimiter) RecordFailure(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.prune(key)
	l.attempts[key] = append(l.attempts[key], time.Now())
}

// Reset clears a key's failure history, called after a successful login so
// a legitimate user isn't left partially throttled by earlier typos.
func (l *LoginLimiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	delete(l.attempts, key)
}

// RemainingLockout reports how much longer key must wait before Allow
// returns true again, or 0 if it isn't currently blocked. Mirrors the
// per-account lockout's remaining-time calculation, so both layers can
// share the same client-facing message formatting.
func (l *LoginLimiter) RemainingLockout(key string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.prune(key)
	attempts := l.attempts[key]
	if len(attempts) < l.max {
		return 0
	}
	// attempts is chronologically ordered (oldest first) since prune
	// preserves relative order and entries are always appended with the
	// current time — the oldest surviving attempt determines when the
	// count will next drop below max.
	remaining := l.window - time.Since(attempts[0])
	if remaining < 0 {
		return 0
	}
	return remaining
}

// prune drops attempts older than the window. Callers must hold l.mu.
func (l *LoginLimiter) prune(key string) {
	cutoff := time.Now().Add(-l.window)
	kept := l.attempts[key][:0]
	for _, t := range l.attempts[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(l.attempts, key)
		return
	}
	l.attempts[key] = kept
}

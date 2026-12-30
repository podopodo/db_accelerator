package gateway

import (
	"net"
	"sync"
	"time"
)

const (
	defaultAuthFailures = 5
	defaultAuthWindow   = time.Minute
	defaultAuthLockout  = time.Minute
	defaultAuthEntries  = 4096

	// A host with a working login is not locked out when another program on it
	// uses a wrong password.
	defaultAuthTrust = time.Hour
)

type authAttempt struct {
	failures     int
	windowStart  time.Time
	blockedUntil time.Time
	lastSeen     time.Time
	lastSuccess  time.Time
}

type authLimiter struct {
	mu          sync.Mutex
	attempts    map[string]authAttempt
	now         func() time.Time
	maxFailures int
	window      time.Duration
	lockout     time.Duration
	trust       time.Duration
	maxEntries  int
}

// tags: gateway_login, auth
func newAuthLimiter() *authLimiter {
	return &authLimiter{
		attempts:    make(map[string]authAttempt),
		now:         time.Now,
		maxFailures: defaultAuthFailures,
		window:      defaultAuthWindow,
		lockout:     defaultAuthLockout,
		trust:       defaultAuthTrust,
		maxEntries:  defaultAuthEntries,
	}
}

// tags: gateway_login, auth
func (l *authLimiter) allowed(remoteAddress string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	key := authKey(remoteAddress)
	attempt, ok := l.attempts[key]
	if !ok {
		return true
	}
	if !attempt.blockedUntil.IsZero() && now.Before(attempt.blockedUntil) {
		attempt.lastSeen = now
		l.attempts[key] = attempt
		return false
	}
	return true
}

// tags: gateway_login, auth
func (l *authLimiter) failure(remoteAddress string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	key := authKey(remoteAddress)
	attempt, ok := l.attempts[key]
	if !ok && len(l.attempts) >= l.maxEntries {
		l.evictOldest()
	}
	if !ok || now.Sub(attempt.windowStart) >= l.window {
		attempt = authAttempt{windowStart: now, lastSuccess: attempt.lastSuccess}
	}
	attempt.failures++
	attempt.lastSeen = now
	trusted := !attempt.lastSuccess.IsZero() && now.Sub(attempt.lastSuccess) < l.trust
	if attempt.failures >= l.maxFailures && !trusted {
		attempt.blockedUntil = now.Add(l.lockout)
	}
	l.attempts[key] = attempt
}

// tags: gateway_login, auth
func (l *authLimiter) success(remoteAddress string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	key := authKey(remoteAddress)
	if _, ok := l.attempts[key]; !ok && len(l.attempts) >= l.maxEntries {
		l.evictOldest()
	}
	l.attempts[key] = authAttempt{windowStart: now, lastSeen: now, lastSuccess: now}
}

// tags: gateway_login, auth
func (l *authLimiter) evictOldest() {
	var oldestKey string
	var oldest time.Time
	for key, attempt := range l.attempts {
		if oldestKey == "" || attempt.lastSeen.Before(oldest) {
			oldestKey = key
			oldest = attempt.lastSeen
		}
	}
	delete(l.attempts, oldestKey)
}

// tags: gateway_login, auth
func authKey(remoteAddress string) string {
	host, _, err := net.SplitHostPort(remoteAddress)
	if err == nil && host != "" {
		return host
	}
	return remoteAddress
}

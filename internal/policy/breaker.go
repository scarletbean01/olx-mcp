// Package policy holds the politeness primitives shared by the OLX client:
// a circuit breaker for IP bans and a TTL cache that can serve stale entries.
package policy

import (
	"fmt"
	"sync"
	"time"
)

// OpenError is returned by Breaker.Allow while the circuit is open.
type OpenError struct {
	Until  time.Time
	Reason string
}

func (e *OpenError) Error() string {
	return fmt.Sprintf("circuit open until %s (%s)", e.Until.Format(time.TimeOnly), e.Reason)
}

// Breaker is a minimal time-based circuit breaker. OLX answers 403 to an
// offending IP and retrying only extends the ban, so once tripped we stop
// touching the network entirely until the cooldown has passed.
type Breaker struct {
	mu     sync.Mutex
	now    func() time.Time
	until  time.Time
	reason string
}

func NewBreaker(now func() time.Time) *Breaker {
	if now == nil {
		now = time.Now
	}
	return &Breaker{now: now}
}

// Allow returns nil when requests may proceed, or *OpenError when they may not.
func (b *Breaker) Allow() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.now().Before(b.until) {
		return &OpenError{Until: b.until, Reason: b.reason}
	}
	return nil
}

// Trip opens the circuit for d. A shorter trip never shortens an existing one.
func (b *Breaker) Trip(d time.Duration, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if until := b.now().Add(d); until.After(b.until) {
		b.until, b.reason = until, reason
	}
}

// Reset closes the circuit.
func (b *Breaker) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.until = time.Time{}
}

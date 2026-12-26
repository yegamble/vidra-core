package searchclient

import (
	"sync"
	"time"
)

// breaker is a minimal per-endpoint-group circuit breaker (MASTER-PLAN §2.4): it
// opens after breakerThreshold consecutive transport/5xx failures or
// breakerSlowThreshold consecutive timeouts and, once open, refuses calls until
// breakerCooldown has elapsed, then admits a single half-open probe. A success
// (any 2xx or a service-level 4xx — the service is up, it just rejected the
// request) closes it and resets the count.
//
// A timeout counts for less because it is as likely to be about the query as
// about the service: one viewer typing a misspelt word can time out five times
// in a row while every other query is answered in milliseconds.
type breaker struct {
	mu        sync.Mutex
	failures  int // in timeouts; a failure is worth failureWeight of them
	openedAt  time.Time
	halfOpen  bool
	down      bool // open because of a failure, not of slowness alone
	now       func() time.Time
	threshold int
	cooldown  time.Duration
}

func newBreaker(now func() time.Time) *breaker {
	return &breaker{now: now, threshold: breakerSlowThreshold, cooldown: breakerCooldown}
}

const (
	// breakerThreshold is the consecutive-failure count that opens a group.
	breakerThreshold = 5
	// breakerSlowThreshold is the consecutive-timeout count that opens a group.
	breakerSlowThreshold = 20
	failureWeight        = breakerSlowThreshold / breakerThreshold
	// breakerCooldown is how long an open breaker waits before a half-open probe.
	breakerCooldown = 30 * time.Second
)

// allow reports whether a call may proceed. When the breaker is open and the
// cooldown has elapsed it admits exactly one half-open probe (blocking further
// calls until that probe reports back via success/failure).
func (b *breaker) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failures < b.threshold {
		return true // closed
	}
	if b.halfOpen {
		return false // a probe is already in flight
	}
	if b.now().Sub(b.openedAt) >= b.cooldown {
		b.halfOpen = true
		return true // admit the probe
	}
	return false // still open, cooling down
}

// success closes the breaker.
func (b *breaker) success() {
	b.mu.Lock()
	b.failures = 0
	b.halfOpen = false
	b.down = false
	b.mu.Unlock()
}

// failure records a transport/5xx failure.
func (b *breaker) failure() { b.record(failureWeight, true) }

// slow records a call that did not answer within its deadline.
func (b *breaker) slow() { b.record(1, false) }

// record adds to the count, opening the breaker at the threshold. A failed
// half-open probe re-opens the cooldown window.
func (b *breaker) record(weight int, down bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.halfOpen {
		b.halfOpen = false
		b.openedAt = b.now()
		b.down = down
		return
	}
	wasOpen := b.failures >= b.threshold
	b.failures += weight
	if b.failures < b.threshold {
		return
	}
	if !wasOpen {
		b.openedAt = b.now()
	}
	b.down = b.down || down
}

// abandoned records a call its caller cancelled, which says nothing about the
// service. If it was the half-open probe, the next call takes its place.
func (b *breaker) abandoned() {
	b.mu.Lock()
	b.halfOpen = false
	b.mu.Unlock()
}

// isOpen reports whether the breaker is currently refusing calls (for metrics/
// tests). It does not admit a probe.
func (b *breaker) isOpen() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failures < b.threshold {
		return false
	}
	if b.halfOpen {
		return true
	}
	return b.now().Sub(b.openedAt) < b.cooldown
}

// isDown reports whether the breaker is refusing calls because the service
// failed, rather than because this group's calls take too long.
func (b *breaker) isDown() bool {
	open := b.isOpen()
	b.mu.Lock()
	defer b.mu.Unlock()
	return open && b.down
}

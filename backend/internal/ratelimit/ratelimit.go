// Package ratelimit limits how often one key (a client IP, a username, …)
// may do something, with a token bucket per key.
package ratelimit

import (
	"math"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Settings for a Limiter.
type Settings struct {
	// PerSecond is the steady rate allowed per key.
	PerSecond float64
	// Burst is how many requests a key may make at once.
	Burst int
	// IdleAfter: keys unused for this long are forgotten.
	IdleAfter time.Duration
	// MaxKeys caps memory use. When it is reached and no idle key can be
	// dropped, new keys are refused (fail closed) until old ones expire.
	MaxKeys int
}

// entry is one key's bucket.
type entry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// Limiter is a set of token buckets, one per key. It is safe for concurrent use.
type Limiter struct {
	settings  Settings
	mutex     sync.Mutex
	entries   map[string]*entry
	lastSweep time.Time
}

// New creates a Limiter.
func New(settings Settings) *Limiter {
	return &Limiter{settings: settings, entries: make(map[string]*entry)}
}

// Allow takes one token for key at time now. If none is left it returns
// false and how long until the next one.
func (l *Limiter) Allow(key string, now time.Time) (bool, time.Duration) {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	if now.Sub(l.lastSweep) >= l.settings.IdleAfter {
		l.sweep(now)
	}
	var item *entry
	var found bool
	item, found = l.entries[key]
	if !found {
		if len(l.entries) >= l.settings.MaxKeys {
			l.sweep(now)
			if len(l.entries) >= l.settings.MaxKeys {
				return false, l.settings.IdleAfter
			}
		}
		item = &entry{limiter: rate.NewLimiter(rate.Limit(l.settings.PerSecond), l.settings.Burst)}
		l.entries[key] = item
	}
	item.lastSeen = now

	var reservation *rate.Reservation = item.limiter.ReserveN(now, 1)
	if !reservation.OK() {
		return false, l.settings.IdleAfter
	}
	var delay time.Duration = reservation.DelayFrom(now)
	if delay > 0 {
		reservation.CancelAt(now)
		return false, delay
	}
	return true, 0
}

// Len returns how many keys are tracked (for tests and metrics).
func (l *Limiter) Len() int {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return len(l.entries)
}

// sweep forgets keys that have been idle for IdleAfter. Called with the
// mutex held.
func (l *Limiter) sweep(now time.Time) {
	for key, item := range l.entries {
		if now.Sub(item.lastSeen) >= l.settings.IdleAfter {
			delete(l.entries, key)
		}
	}
	l.lastSweep = now
}

// RetryAfterSeconds rounds a wait up to whole seconds (at least 1), for the
// Retry-After header.
func RetryAfterSeconds(wait time.Duration) int {
	var seconds float64 = math.Ceil(wait.Seconds())
	if seconds < 1 {
		return 1
	}
	if seconds > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(seconds)
}

// ipv6PrefixBits groups IPv6 clients by /64: one home or server usually
// gets a whole /64, so per-address limits would be easy to dodge.
const ipv6PrefixBits int = 64

// IPKey returns the rate-limit key for a client address: the address for
// IPv4, its /64 network for IPv6.
func IPKey(addr netip.Addr) string {
	addr = addr.Unmap()
	if addr.Is6() {
		var prefix netip.Prefix
		var err error
		prefix, err = addr.Prefix(ipv6PrefixBits)
		if err == nil {
			return prefix.String()
		}
	}
	return addr.String()
}

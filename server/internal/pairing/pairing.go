// Package pairing holds the pieces shared by memd's one-time pairing codes:
// the code format, a single-use in-memory code store, and the per-key attempt
// throttle that guards the unauthenticated redeem endpoints. The phone-app
// pairing (ui) and the rc machine pairing (tunnel) both build on it.
package pairing

import (
	"crypto/rand"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// Alphabet is A-Z2-9 minus the lookalikes 0/O and 1/I: 32 symbols, so 9
	// chars carry 45 bits — far beyond what a minutes-long TTL and a per-IP
	// throttle leave guessable.
	Alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	// CodeLength is the code length without the display grouping.
	CodeLength = 9
)

// Store holds pending codes in memory only: a restart forgets them, which is
// fine — the dashboard just mints another. One outstanding code per user;
// minting replaces the previous one. Each code carries a value of type T
// alongside the user id, handed back on redeem.
type Store[T any] struct {
	mu     sync.Mutex
	byCode map[string]entry[T]
	byUser map[string]string
	ttl    time.Duration
	// Now is the clock; tests move it to expire codes.
	Now func() time.Time
}

type entry[T any] struct {
	userID    string
	value     T
	expiresAt time.Time
}

// NewStore returns an empty store whose codes live for ttl.
func NewStore[T any](ttl time.Duration) *Store[T] {
	return &Store[T]{
		byCode: make(map[string]entry[T]),
		byUser: make(map[string]string),
		ttl:    ttl,
		Now:    time.Now,
	}
}

// TTL is how long a freshly minted code stays valid.
func (p *Store[T]) TTL() time.Duration { return p.ttl }

// Mint issues a new code for userID, replacing any code the user still holds.
func (p *Store[T]) Mint(userID string, value T) (code string, expiresAt time.Time, err error) {
	code, err = NewCode()
	if err != nil {
		return "", time.Time{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.Now()
	// Lazy sweep: pending codes are bounded by the user count, so a full pass
	// on mint stays cheap and keeps abandoned codes from lingering.
	for c, e := range p.byCode {
		if now.After(e.expiresAt) {
			delete(p.byCode, c)
			if p.byUser[e.userID] == c {
				delete(p.byUser, e.userID)
			}
		}
	}
	if prev, ok := p.byUser[userID]; ok {
		delete(p.byCode, prev)
	}
	expiresAt = now.Add(p.ttl)
	p.byCode[code] = entry[T]{userID: userID, value: value, expiresAt: expiresAt}
	p.byUser[userID] = code
	return code, expiresAt, nil
}

// Redeem consumes a code: a valid code works exactly once. raw may be in any
// case and carry the display grouping.
func (p *Store[T]) Redeem(raw string) (userID string, value T, ok bool) {
	code := Normalize(raw)
	if len(code) != CodeLength {
		return "", value, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, found := p.byCode[code]
	if !found {
		return "", value, false
	}
	delete(p.byCode, code)
	if p.byUser[e.userID] == code {
		delete(p.byUser, e.userID)
	}
	if p.Now().After(e.expiresAt) {
		return "", value, false
	}
	return e.userID, e.value, true
}

// Normalize accepts what people type: any case, with or without the display
// grouping (dashes or spaces).
func Normalize(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		if r == '-' || r == ' ' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Group renders a code for display: XXX-XXX-XXX.
func Group(code string) string {
	if len(code) != CodeLength {
		return code
	}
	return code[:3] + "-" + code[3:6] + "-" + code[6:]
}

// NewCode returns a fresh random code, ungrouped.
func NewCode() (string, error) {
	raw := make([]byte, CodeLength)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	out := make([]byte, CodeLength)
	for i, v := range raw {
		// len(Alphabet) is 32, which divides 256 evenly: no modulo bias.
		out[i] = Alphabet[int(v)%len(Alphabet)]
	}
	return string(out), nil
}

// Limiter is a sliding-window attempt counter per key: an IP for the redeem
// endpoints, an IP or an account for sync bucket exports.
type Limiter struct {
	mu     sync.Mutex
	hits   map[string][]time.Time
	limit  int
	window time.Duration
	now    func() time.Time
}

// NewLimiter allows limit attempts per key within any window.
func NewLimiter(limit int, window time.Duration) *Limiter {
	return &Limiter{
		hits:   make(map[string][]time.Time),
		limit:  limit,
		window: window,
		now:    time.Now,
	}
}

// Allow records an attempt for key and reports whether it is within budget.
func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cutoff := now.Add(-l.window)
	// Keep the map bounded: when it grows past a sane size, drop every key
	// whose window has fully passed.
	if len(l.hits) > 1024 {
		for k, ts := range l.hits {
			if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
				delete(l.hits, k)
			}
		}
	}
	ts := l.hits[key]
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.limit {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, now)
	return true
}

// RetryIn is how long until key may try again: until its oldest counted
// attempt leaves the window.
func (l *Limiter) RetryIn(key string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	ts := l.hits[key]
	if len(ts) < l.limit {
		return 0
	}
	return max(ts[0].Add(l.window).Sub(l.now()), time.Second)
}

// ClientIP is the throttle key. Behind a reverse proxy every request shares
// the proxy's RemoteAddr, so the last X-Forwarded-For hop — the one appended
// by our own proxy — is preferred, mirroring the trust memd places in
// X-Forwarded-Proto.
func ClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

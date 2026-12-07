package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

type credential struct {
	login     string
	loginHash [32]byte
	passHash  [32]byte
}

type authenticator struct {
	creds []credential
}

func newAuthenticator(users []userConfig) *authenticator {
	a := &authenticator{}
	for _, u := range users {
		a.creds = append(a.creds, credential{
			login:     u.Login,
			loginHash: sha256.Sum256([]byte(u.Login)),
			passHash:  sha256.Sum256([]byte(u.Password)),
		})
	}
	return a
}

// check returns the login if the pair matches a configured user. It compares
// fixed-size hashes in constant time against every user, without an early
// exit, so timing does not reveal which part was wrong.
func (a *authenticator) check(login, password string) (string, bool) {
	lh := sha256.Sum256([]byte(login))
	ph := sha256.Sum256([]byte(password))
	match := -1
	for i := range a.creds {
		l := subtle.ConstantTimeCompare(lh[:], a.creds[i].loginHash[:])
		p := subtle.ConstantTimeCompare(ph[:], a.creds[i].passHash[:])
		if l&p == 1 {
			match = i
		}
	}
	if match < 0 {
		return "", false
	}
	return a.creds[match].login, true
}

// failureLimiter blocks a client for blockFor after `limit` failed logins
// within `window`. While blocked every request gets 403, even with correct
// credentials, so guessing cannot continue.
type failureLimiter struct {
	mu         sync.Mutex
	entries    map[string]*failureEntry
	limit      int
	window     time.Duration
	blockFor   time.Duration
	maxTracked int
}

type failureEntry struct {
	count        int
	windowStart  time.Time
	blockedUntil time.Time
}

func newFailureLimiter() *failureLimiter {
	return &failureLimiter{
		entries:    map[string]*failureEntry{},
		limit:      10,
		window:     15 * time.Minute,
		blockFor:   time.Hour,
		maxTracked: 20000,
	}
}

func (l *failureLimiter) blocked(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[key]
	return e != nil && now.Before(e.blockedUntil)
}

// fail records a failed attempt. It returns true when this attempt started a block.
func (l *failureLimiter) fail(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[key]
	if e == nil {
		if len(l.entries) >= l.maxTracked {
			return false
		}
		e = &failureEntry{windowStart: now}
		l.entries[key] = e
	}
	if now.Sub(e.windowStart) > l.window {
		e.count = 0
		e.windowStart = now
	}
	e.count++
	if e.count >= l.limit {
		e.blockedUntil = now.Add(l.blockFor)
		e.count = 0
		e.windowStart = now
		return true
	}
	return false
}

func (l *failureLimiter) cleanup(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, e := range l.entries {
		if !now.Before(e.blockedUntil) && now.Sub(e.windowStart) > l.window {
			delete(l.entries, k)
		}
	}
}

// clientKey identifies the client for rate limiting: the IPv4 address or
// the IPv6 /64 network (one host usually owns a whole /64).
// Forwarding headers are only used when the config says a trusted reverse
// proxy sits in front; otherwise anyone could fake them.
func clientKey(r *http.Request, trustProxy bool) string {
	addr := ""
	if trustProxy {
		if vals := r.Header.Values("X-Forwarded-For"); len(vals) > 0 {
			// The proxy appends the address it saw, so the last entry is the
			// only one that cannot be forged by the client.
			parts := strings.Split(vals[len(vals)-1], ",")
			addr = strings.TrimSpace(parts[len(parts)-1])
		} else if v := r.Header.Get("X-Real-Ip"); v != "" {
			addr = strings.TrimSpace(v)
		}
	}
	if addr == "" {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		addr = host
	}
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return truncateRunes(addr, 64)
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		if p, err := ip.Prefix(64); err == nil {
			return p.String()
		}
	}
	return ip.String()
}

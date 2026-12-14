package api

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

const (
	// qoderRejectTTL is how long a key that failed authentication stays rejected
	// without a new lookup. It bounds how long re-enabling a key takes to be
	// visible, and it is what keeps a retry storm off the database.
	qoderRejectTTL = 30 * time.Second
	// qoderRejectMaxEntries bounds the negative cache so key enumeration cannot
	// grow it without limit.
	qoderRejectMaxEntries = 4096
	// qoderIPFailureLimit is how many failed exchanges one client address may
	// produce per window before it is rate limited.
	qoderIPFailureLimit = 30
	// qoderIPFailureWindow is the sliding window for the per-address limit.
	qoderIPFailureWindow = time.Minute
	// qoderIPMaxEntries bounds the per-address map.
	qoderIPMaxEntries = 4096
)

// qoderIPWindow counts failed exchanges for one client address in one window.
type qoderIPWindow struct {
	start    time.Time
	failures int
}

// qoderExchangeGuard absorbs repeated failed key exchanges.
//
// The API key cache already keeps a short negative entry, but each attempt still
// reaches it and logs a load failure. This guard sits in front of the lookup: a key
// that just failed is refused without touching the database, and an address that
// keeps failing is rate limited, which is what actually stops enumeration (each
// attempt uses a different key, so a per-key cache alone does not).
type qoderExchangeGuard struct {
	mu sync.Mutex

	rejected  map[string]time.Time
	ipWindows map[string]*qoderIPWindow
}

func newQoderExchangeGuard() *qoderExchangeGuard {
	return &qoderExchangeGuard{
		rejected:  make(map[string]time.Time),
		ipWindows: make(map[string]*qoderIPWindow),
	}
}

// hashKey derives the negative cache key. The issued key itself is never stored,
// so a memory dump of the guard does not reveal valid or attempted credentials.
func hashKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))

	return hex.EncodeToString(sum[:])
}

// isRejected reports whether this key failed recently enough to skip the lookup.
func (g *qoderExchangeGuard) isRejected(keyHash string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	expiry, ok := g.rejected[keyHash]
	if !ok {
		return false
	}

	if time.Now().After(expiry) {
		delete(g.rejected, keyHash)

		return false
	}

	return true
}

// reject records a failed key for qoderRejectTTL.
func (g *qoderExchangeGuard) reject(keyHash string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := time.Now()

	if len(g.rejected) >= qoderRejectMaxEntries {
		for k, expiry := range g.rejected {
			if now.After(expiry) {
				delete(g.rejected, k)
			}
		}

		// Still full: the entries are all live, so the cache is not helping.
		// Dropping it is safe (it only makes the next attempt hit the database).
		if len(g.rejected) >= qoderRejectMaxEntries {
			g.rejected = make(map[string]time.Time)
		}
	}

	g.rejected[keyHash] = now.Add(qoderRejectTTL)
}

// allowIP reports whether this address may attempt an exchange.
//
// It only counts failures, so a healthy client is never throttled.
func (g *qoderExchangeGuard) allowIP(ip string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	window, ok := g.ipWindows[ip]
	if !ok {
		return true
	}

	now := time.Now()
	if now.Sub(window.start) >= qoderIPFailureWindow {
		delete(g.ipWindows, ip)

		return true
	}

	return window.failures < qoderIPFailureLimit
}

// recordIPFailure counts one failed exchange against the address.
func (g *qoderExchangeGuard) recordIPFailure(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := time.Now()

	if len(g.ipWindows) >= qoderIPMaxEntries {
		for k, window := range g.ipWindows {
			if now.Sub(window.start) >= qoderIPFailureWindow {
				delete(g.ipWindows, k)
			}
		}

		if len(g.ipWindows) >= qoderIPMaxEntries {
			g.ipWindows = make(map[string]*qoderIPWindow)
		}
	}

	window, ok := g.ipWindows[ip]
	if !ok || now.Sub(window.start) >= qoderIPFailureWindow {
		g.ipWindows[ip] = &qoderIPWindow{start: now, failures: 1}

		return
	}

	window.failures++
}

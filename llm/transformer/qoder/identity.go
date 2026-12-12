package qoder

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// taskIdentity is the identity a Qoder "task" carries across the calls of one
// agent turn.
//
// The upstream groups a turn by these fields: a tool loop that presented a fresh
// session and request set on every call would be counted as one conversation per
// step and quickly hit the daily billing cap.
type taskIdentity struct {
	SessionID    string
	RequestSetID string
	BusinessID   string
	BeginAt      int64
}

const (
	taskTTL         = 30 * time.Minute
	taskRegistryMax = 1024
)

type taskEntry struct {
	identity  taskIdentity
	expiresAt time.Time
}

// taskRegistry keeps one identity per (credential, model, opening user message).
//
// The opening user message is the discriminator because it stays constant across
// a tool loop while the message list grows, and it differs between conversations.
type taskRegistry struct {
	mu      sync.Mutex
	entries map[string]taskEntry
}

func newTaskRegistry() *taskRegistry {
	return &taskRegistry{entries: make(map[string]taskEntry)}
}

// resolve returns the identity for a task, minting one on first sight.
func (r *taskRegistry) resolve(credentialID, modelKey, openingUserText string) taskIdentity {
	digest := shortDigest(openingUserText)
	key := credentialID + "\x00" + modelKey + "\x00" + digest

	now := time.Now()

	r.mu.Lock()
	defer r.mu.Unlock()

	if entry, ok := r.entries[key]; ok && now.Before(entry.expiresAt) {
		return entry.identity
	}

	r.evictLocked(now)

	seed := credentialID + ":" + modelKey + ":" + digest
	identity := taskIdentity{
		SessionID:    deriveID(seed, "qoder-session"),
		RequestSetID: deriveID(seed, "qoder-request-set"),
		BusinessID:   deriveID(seed, "qoder-business"),
		BeginAt:      now.UnixMilli(),
	}

	r.entries[key] = taskEntry{identity: identity, expiresAt: now.Add(taskTTL)}

	return identity
}

// evictLocked drops expired entries and keeps the registry bounded.
func (r *taskRegistry) evictLocked(now time.Time) {
	for key, entry := range r.entries {
		if now.After(entry.expiresAt) {
			delete(r.entries, key)
		}
	}

	// A busy gateway can still outgrow the bound; drop arbitrary entries rather
	// than grow without limit. Losing one only mints a fresh identity later.
	for len(r.entries) >= taskRegistryMax {
		for key := range r.entries {
			delete(r.entries, key)

			break
		}
	}
}

// shortDigest is a stable 16-character digest of a string.
func shortDigest(value string) string {
	sum := sha256.Sum256([]byte(value))

	return hex.EncodeToString(sum[:])[:16]
}

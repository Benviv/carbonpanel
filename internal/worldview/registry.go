// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package worldview

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"sync"
	"time"
)

var (
	// ErrSessionCapacity reports that the registry is at its live-session
	// ceiling and refused to issue a new map key. Callers should surface this
	// as a retryable resource-exhausted condition, not an internal failure.
	ErrSessionCapacity = errors.New("worldview: map session capacity reached")
	// errSessionKeyGeneration reports that key entropy was unavailable. It is a
	// hard failure distinct from a capacity refusal.
	errSessionKeyGeneration = errors.New("worldview: map session key generation failed")
)

// session binds an opaque map key to one user and one concrete world. The key
// is not a credential: every proxied request still authenticates with the
// panel cookie/bearer token and re-checks world_view/read for the server.
type session struct {
	Key        string
	ServerID   string
	WorldKey   string
	UserID     string
	Expires    time.Time
	native     nativeScope
	discovered bool
}

// maxSessions bounds the in-memory registry so repeated session issuance
// cannot grow without limit. At the ceiling new keys are refused rather than
// evicting another user's live session.
const maxSessions = 4096

// SessionRegistry is a mutex-protected, in-memory registry with lazy expiry
// cleanup. Lazy cleanup avoids an unowned background goroutine while expired
// keys are still removed on every Issue and Resolve.
type SessionRegistry struct {
	mu    sync.Mutex
	byKey map[string]*session
	now   func() time.Time
	limit int
}

func NewSessionRegistry() *SessionRegistry {
	return &SessionRegistry{byKey: make(map[string]*session), now: time.Now, limit: maxSessions}
}

// Issue creates a new key. serverID/userID must be non-empty; callers derive
// them from the authenticated RPC context rather than from request input. It
// returns an empty key when key entropy is unavailable or the registry is at
// capacity; existing sessions remain resolvable until they expire. Callers
// that need to distinguish the two failures can use issue.
func (r *SessionRegistry) Issue(serverID, worldKey, userID string, ttl time.Duration) (string, time.Time) {
	key, expires, _ := r.issue(serverID, worldKey, userID, ttl, nativeScope{}, false)
	return key, expires
}

// issue is the internal issuance path. It reports ErrSessionCapacity when the
// registry is full and errSessionKeyGeneration when key entropy is unavailable
// so the RPC handler can map each to the right client-visible code.
func (r *SessionRegistry) issue(serverID, worldKey, userID string, ttl time.Duration, native nativeScope, discovered bool) (string, time.Time, error) {
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand failure is a hard failure; return no key so the caller
		// reports an unavailable session rather than a predictable one.
		return "", time.Time{}, errSessionKeyGeneration
	}
	key := base64.RawURLEncoding.EncodeToString(buf)
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.currentTime()
	r.cleanupLocked(now)
	if r.limit > 0 && len(r.byKey) >= r.limit {
		return "", time.Time{}, ErrSessionCapacity
	}
	s := &session{
		Key: key, ServerID: serverID, WorldKey: worldKey,
		UserID: userID, Expires: now.Add(ttl), native: native, discovered: discovered,
	}
	r.byKey[key] = s
	return key, s.Expires, nil
}

// Resolve returns a live session or ok=false. Expired keys are removed and
// never cause an upstream request.
func (r *SessionRegistry) Resolve(key string) (session, bool) {
	if key == "" {
		return session{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.currentTime()
	r.cleanupLocked(now)
	s, ok := r.byKey[key]
	if !ok || !now.Before(s.Expires) {
		delete(r.byKey, key)
		return session{}, false
	}
	return *s, true
}

// Len is used by tests and diagnostics only.
func (r *SessionRegistry) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.byKey)
}

func (r *SessionRegistry) currentTime() time.Time {
	if r == nil || r.now == nil {
		return time.Now()
	}
	return r.now()
}

func (r *SessionRegistry) cleanupLocked(now time.Time) {
	if r.byKey == nil {
		return
	}
	for key, s := range r.byKey {
		if !now.Before(s.Expires) {
			delete(r.byKey, key)
		}
	}
}

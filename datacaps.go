package main

import (
	"crypto/rand"
	"encoding/base64"
	"sync"
	"time"
)

// Capabilities: the short-lived secrets in a data URL.
//
// <prefix>_data_url mints one for a handle, and the data listener (see
// dataroute.go) serves that handle's rows to whoever presents it, together
// with the data token and the same user header the capability was minted for.
// A capability names a handle and copies no rows: it is never newer or older
// than the store's own data, and a handle the store has dropped makes every
// capability for it useless.

// defaultDataURLTTL is how long a capability lives after it is minted.
const defaultDataURLTTL = 10 * time.Minute

// dataCapsPerOwner is the most live capabilities one owner may hold. Past it
// the oldest goes first, so a model minting in a loop cannot grow the map.
const dataCapsPerOwner = 200

// dataCapBytes is the capability's entropy: 128 bits, 22 characters of
// unpadded base64url, short enough that a model copies it intact.
const dataCapBytes = 16

// dataCap is one minted capability.
type dataCap struct {
	owner   string
	handle  string
	made    time.Time
	expires time.Time
}

// dataCapStore holds every live capability of this process.
type dataCapStore struct {
	mu   sync.Mutex
	ttl  time.Duration
	caps map[string]*dataCap
	now  func() time.Time
}

func newDataCapStore(ttl time.Duration) *dataCapStore {
	return &dataCapStore{ttl: ttl, caps: map[string]*dataCap{}, now: time.Now}
}

// newDataCapID is a fresh random capability.
func newDataCapID() (string, error) {
	var b [dataCapBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// mint makes a capability for owner's handle and returns it with its expiry.
func (s *dataCapStore) mint(owner, handle string) (string, time.Time, error) {
	id, err := newDataCapID()
	if err != nil {
		return "", time.Time{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.sweepLocked(now)
	var oldestID string
	var oldest *dataCap
	count := 0
	for cid, c := range s.caps {
		if c.owner != owner {
			continue
		}
		count++
		if oldest == nil || c.made.Before(oldest.made) {
			oldestID, oldest = cid, c
		}
	}
	if count >= dataCapsPerOwner && oldest != nil {
		delete(s.caps, oldestID)
	}
	c := &dataCap{owner: owner, handle: handle, made: now, expires: now.Add(s.ttl)}
	s.caps[id] = c
	return id, c.expires, nil
}

// lookup returns the live capability id names, or false when there is none:
// never minted, expired, or pushed out by newer ones.
func (s *dataCapStore) lookup(id string) (dataCap, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.now())
	c, ok := s.caps[id]
	if !ok {
		return dataCap{}, false
	}
	return *c, true
}

// sweepLocked drops every expired capability.
func (s *dataCapStore) sweepLocked(now time.Time) {
	for id, c := range s.caps {
		if !now.Before(c.expires) {
			delete(s.caps, id)
		}
	}
}

// len is how many live capabilities there are, for tests.
func (s *dataCapStore) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.now())
	return len(s.caps)
}

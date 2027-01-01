// Copyright (C) 2026  mieru authors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package cipher

import (
	"fmt"
	"sync"
	"time"

	"github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/rng"
)

const (
	// TicketRotationInterval is the 15-minute rotation cadence of the server 0-RTT ticket ring.
	TicketRotationInterval = 15 * time.Minute

	// TicketValidityDuration is the 30-minute total validity window of each server 0-RTT ticket.
	TicketValidityDuration = 30 * time.Minute

	// MaxTicketLifetimeSec is the maximum wire ticket lifetime seconds.
	MaxTicketLifetimeSec = 1800

	// DefaultTicketCacheCapacity is the default maximum number of endpoints cached by TicketCache.
	DefaultTicketCacheCapacity = 256
)

// TicketInfo holds the public metadata of a server 0-RTT ticket transmitted to
// clients in ServerHello or underlayControlS2C(hasTicketRefresh=1).
type TicketInfo struct {
	KeyID       uint32
	LifetimeSec uint16
	PublicKey   [32]byte
}

type serverTicketSlot struct {
	keyID     uint32
	privKey   [32]byte
	pubKey    [32]byte
	expiresAt time.Time
}

func (s *serverTicketSlot) zero() {
	if s == nil {
		return
	}
	ZeroKey32(&s.privKey)
	s.keyID = 0
	s.pubKey = [32]byte{}
	s.expiresAt = time.Time{}
}

// TicketRing manages the server's in-memory-only 2-slot [currTicket, prevTicket]
// 0-RTT X25519 keypair ring. Ticket private keys are never persisted or exported
// and are explicitly zeroed in RAM upon eviction or Close.
type TicketRing struct {
	clock *common.Clock

	mu   sync.RWMutex
	curr *serverTicketSlot
	prev *serverTicketSlot
}

// NewTicketRing initializes a server 0-RTT TicketRing with a random non-zero
// ticketKeyID and a fresh X25519 keypair valid for TicketValidityDuration (30m).
func NewTicketRing() (*TicketRing, error) {
	return NewTicketRingWithClock(nil)
}

// NewTicketRingWithClock initializes a TicketRing backed by clock (or real time if nil).
func NewTicketRingWithClock(clock *common.Clock) (*TicketRing, error) {
	priv, pub, err := GenerateX25519Keypair()
	if err != nil {
		return nil, err
	}
	defer ZeroKey32(&priv)

	r := &TicketRing{
		clock: clock,
	}
	now := r.now()
	r.curr = &serverTicketSlot{
		keyID:     rng.NonZeroUint32(),
		privKey:   priv,
		pubKey:    pub,
		expiresAt: now.Add(TicketValidityDuration),
	}
	return r, nil
}

func (r *TicketRing) now() time.Time {
	if r.clock != nil {
		return r.clock.Now()
	}
	return time.Now()
}

func remainingTicketLifetimeSec(now, expiresAt time.Time) uint16 {
	rem := expiresAt.Sub(now)
	if rem <= 0 {
		return 0
	}
	sec := int64(rem / time.Second)
	if sec > MaxTicketLifetimeSec {
		sec = MaxTicketLifetimeSec
	}
	return uint16(sec)
}

// Current returns the public TicketInfo for the current ticket slot.
// If the ring is closed or the current ticket has expired, a zero TicketInfo is returned.
func (r *TicketRing) Current() TicketInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if r.curr == nil {
		return TicketInfo{}
	}
	now := r.now()
	remSec := remainingTicketLifetimeSec(now, r.curr.expiresAt)
	if remSec == 0 {
		return TicketInfo{}
	}
	return TicketInfo{
		KeyID:       r.curr.keyID,
		LifetimeSec: remSec,
		PublicKey:   r.curr.pubKey,
	}
}

// Rotate generates a fresh X25519 ticket keypair with incremented non-zero keyID,
// moves the previous currTicket into prevTicket, and explicitly zeroes the evicted
// prevTicket's private key in RAM.
func (r *TicketRing) Rotate() (TicketInfo, error) {
	priv, pub, err := GenerateX25519Keypair()
	if err != nil {
		return TicketInfo{}, err
	}
	defer ZeroKey32(&priv)

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.curr == nil {
		return TicketInfo{}, fmt.Errorf("cipher: ticket ring is closed")
	}

	nextID := r.curr.keyID + 1
	if nextID == 0 {
		nextID = 1
	}
	now := r.now()
	nextSlot := &serverTicketSlot{
		keyID:     nextID,
		privKey:   priv,
		pubKey:    pub,
		expiresAt: now.Add(TicketValidityDuration),
	}

	evicted := r.prev
	if now.Before(r.curr.expiresAt) {
		r.prev = r.curr
	} else {
		r.curr.zero()
		r.prev = nil
	}
	r.curr = nextSlot
	if evicted != nil {
		evicted.zero()
	}

	return TicketInfo{
		KeyID:       nextSlot.keyID,
		LifetimeSec: remainingTicketLifetimeSec(now, nextSlot.expiresAt),
		PublicKey:   nextSlot.pubKey,
	}, nil
}

// HasActiveTicket reports whether keyID matches an unexpired ticket in [currTicket, prevTicket].
func (r *TicketRing) HasActiveTicket(keyID uint32) bool {
	if keyID == 0 {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	now := r.now()
	if r.curr != nil && r.curr.keyID == keyID && now.Before(r.curr.expiresAt) {
		return true
	}
	if r.prev != nil && r.prev.keyID == keyID && now.Before(r.prev.expiresAt) {
		return true
	}
	return false
}

// DeriveEarlyDataKey looks up keyID in [currTicket, prevTicket] and, if active
// and unexpired, computes the 0-RTT earlyC2SKey.
//
// If keyID is unknown or expired, found is false and err is nil.
//
// If keyID matched an active ticket but X25519DH failed (e.g., low-order peer key),
// found is true and err is non-nil.
func (r *TicketRing) DeriveEarlyDataKey(
	keyID uint32,
	epochKey, clientEphPub [32]byte,
	clientWireNonce [24]byte,
	clientHelloTag [16]byte,
	transportByte uint8,
) (earlyC2SKey [32]byte, found bool, err error) {
	checkTransportByteV4(transportByte)
	if keyID == 0 {
		return [32]byte{}, false, nil
	}

	var privCopy [32]byte
	defer ZeroKey32(&privCopy)

	r.mu.RLock()
	now := r.now()
	if r.curr != nil && r.curr.keyID == keyID && now.Before(r.curr.expiresAt) {
		privCopy = r.curr.privKey
		found = true
	} else if r.prev != nil && r.prev.keyID == keyID && now.Before(r.prev.expiresAt) {
		privCopy = r.prev.privKey
		found = true
	}
	r.mu.RUnlock()

	if !found {
		return [32]byte{}, false, nil
	}

	earlyC2SKey, err = DeriveEarlyDataKeyV4(epochKey, privCopy, clientEphPub, clientWireNonce, clientHelloTag, transportByte)
	if err != nil {
		return [32]byte{}, true, err
	}
	return earlyC2SKey, true, nil
}

// Close explicitly zeroes all ticket private keys in RAM and clears both slots.
func (r *TicketRing) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.curr != nil {
		r.curr.zero()
		r.curr = nil
	}
	if r.prev != nil {
		r.prev.zero()
		r.prev = nil
	}
}

type clientTicketEntry struct {
	keyID     uint32
	pubKey    [32]byte
	expiresAt time.Time
}

// TicketCache stores the latest server 0-RTT ticket in memory per server endpoint,
// automatically evicting entries upon local monotonic expiry and bounding capacity.
type TicketCache struct {
	clock    *common.Clock
	capacity int

	mu      sync.Mutex
	entries map[string]clientTicketEntry
}

// NewTicketCache creates a new in-memory client per-endpoint 0-RTT ticket cache.
func NewTicketCache() *TicketCache {
	return NewTicketCacheWithClock(nil)
}

// NewTicketCacheWithClock creates a TicketCache backed by clock (or real time if nil).
func NewTicketCacheWithClock(clock *common.Clock) *TicketCache {
	return newTicketCache(clock, DefaultTicketCacheCapacity)
}

func newTicketCache(clock *common.Clock, capacity int) *TicketCache {
	if capacity <= 0 {
		capacity = DefaultTicketCacheCapacity
	}
	return &TicketCache{
		clock:    clock,
		capacity: capacity,
		entries:  make(map[string]clientTicketEntry),
	}
}

func (c *TicketCache) now() time.Time {
	if c.clock != nil {
		return c.clock.Now()
	}
	return time.Now()
}

// Put stores the latest server 0-RTT ticket for endpoint.
//
// Invalid tickets (empty endpoint, zero keyID, zero or >1800s lifetime,
// or all-zero public key) are ignored.
//
// When at capacity for a new endpoint, expired entries are pruned first;
// if still full, the earliest-expiring entry is evicted.
func (c *TicketCache) Put(endpoint string, info TicketInfo) {
	var zeroPub [32]byte
	if endpoint == "" || info.KeyID == 0 || info.LifetimeSec == 0 || info.LifetimeSec > MaxTicketLifetimeSec || info.PublicKey == zeroPub {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	if _, exists := c.entries[endpoint]; !exists && len(c.entries) >= c.capacity {
		for ep, entry := range c.entries {
			if !now.Before(entry.expiresAt) {
				delete(c.entries, ep)
			}
		}
		for len(c.entries) >= c.capacity {
			var victim string
			var victimExpiry time.Time
			first := true
			for ep, entry := range c.entries {
				if first || entry.expiresAt.Before(victimExpiry) || (entry.expiresAt.Equal(victimExpiry) && ep < victim) {
					victim = ep
					victimExpiry = entry.expiresAt
					first = false
				}
			}
			if first {
				break
			}
			delete(c.entries, victim)
		}
	}
	c.entries[endpoint] = clientTicketEntry{
		keyID:     info.KeyID,
		pubKey:    info.PublicKey,
		expiresAt: now.Add(time.Duration(info.LifetimeSec) * time.Second),
	}
}

// Get returns the active 0-RTT ticket for endpoint, evicting it automatically if expired.
func (c *TicketCache) Get(endpoint string) (TicketInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[endpoint]
	if !ok {
		return TicketInfo{}, false
	}
	now := c.now()
	if !now.Before(entry.expiresAt) {
		delete(c.entries, endpoint)
		return TicketInfo{}, false
	}
	remSec := remainingTicketLifetimeSec(now, entry.expiresAt)
	if remSec == 0 {
		remSec = 1
	}
	return TicketInfo{
		KeyID:       entry.keyID,
		LifetimeSec: remSec,
		PublicKey:   entry.pubKey,
	}, true
}

// Delete removes any cached ticket for endpoint.
func (c *TicketCache) Delete(endpoint string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, endpoint)
}

// Invalidate removes the cached ticket for endpoint only if its keyID matches,
// preventing a stale fallback from clobbering a newer refreshed ticket.
func (c *TicketCache) Invalidate(endpoint string, keyID uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[endpoint]; ok && entry.keyID == keyID {
		delete(c.entries, endpoint)
	}
}

// Len returns the number of entries currently stored in the cache.
func (c *TicketCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

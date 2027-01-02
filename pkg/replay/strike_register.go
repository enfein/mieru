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

package replay

import (
	crand "crypto/rand"
	"encoding/binary"
	"io"
	"sync"

	"github.com/enfein/mieru/v3/pkg/common"
	"golang.org/x/sys/cpu"
)

const (
	// StrikeRegisterShards is the number of cache-line-padded shards in StrikeRegister.
	StrikeRegisterShards = 64

	// StrikeShardCapacity is the maximum number of entries in a shard's current table
	// before triggering a capacity rotation and 0-RTT cooldown.
	StrikeShardCapacity = 16384

	// StrikeExpireIntervalSec is the time-based rotation interval in seconds
	// (> 240s two-sided ±120s clock tolerance plus 45s max TCP handshake deadline).
	StrikeExpireIntervalSec int64 = 300

	// Strike0RTTCooldownSec is the per-shard 0-RTT disable duration in seconds after a capacity eviction
	// (> 240s two-sided ±120s clock tolerance plus 45s max TCP handshake deadline).
	Strike0RTTCooldownSec int64 = 300
)

// StrikeKey is the 128-bit SipHash-2-4 replay identifier of a protocol v4 ClientHello.
type StrikeKey [2]uint64

type strikeShard struct {
	mu                         sync.RWMutex
	current                    map[StrikeKey]struct{}
	previous                   map[StrikeKey]struct{}
	lastRotateServerSec        int64
	lastCapacityEvictServerSec int64
	hasCapacityEvicted         bool
	_                          cpu.CacheLinePad
}

// StrikeRegister implements the Tier-1 protocol v4 handshake anti-replay register.
//
// It partitions 128-bit SipHash-2-4 strike keys across 64 cache-line-padded
// shards. Each shard maintains current and previous maps rotating every 300s
// or upon reaching 16,384 entries. Capacity-triggered eviction disables 0-RTT
// acceptance on that shard for 300s anchored strictly to the server's monotonic
// clock while continuing to accept 1-RTT handshakes.
type StrikeRegister struct {
	seedK0            uint64
	seedK1            uint64
	clock             *common.Clock
	shardCapacity     int
	expireIntervalSec int64
	cooldownSec       int64
	_                 cpu.CacheLinePad
	shards            [StrikeRegisterShards]strikeShard
}

// NewStrikeRegister creates a 64-shard StrikeRegister with a fresh 128-bit
// CSPRNG SipHash seed and the default capacity, rotation, and cooldown settings.
func NewStrikeRegister() *StrikeRegister {
	return NewStrikeRegisterWithClock(nil)
}

// NewStrikeRegisterWithClock creates a StrikeRegister backed by clock
// (or the process monotonic-anchored Unix clock if clock is nil).
func NewStrikeRegisterWithClock(clock *common.Clock) *StrikeRegister {
	return newStrikeRegister(clock, StrikeShardCapacity, StrikeExpireIntervalSec, Strike0RTTCooldownSec)
}

func newStrikeRegister(clock *common.Clock, shardCapacity int, expireIntervalSec, cooldownSec int64) *StrikeRegister {
	if shardCapacity <= 0 {
		panic("replay: strike shard capacity must be positive")
	}
	if expireIntervalSec <= 0 {
		panic("replay: strike expire interval must be positive")
	}
	if cooldownSec < 0 {
		panic("replay: strike 0-RTT cooldown cannot be negative")
	}

	var seed [16]byte
	if _, err := io.ReadFull(crand.Reader, seed[:]); err != nil {
		panic("replay: crypto/rand read failed: " + err.Error())
	}
	k0 := binary.LittleEndian.Uint64(seed[0:8])
	k1 := binary.LittleEndian.Uint64(seed[8:16])
	for i := range seed {
		seed[i] = 0
	}

	r := &StrikeRegister{
		seedK0:            k0,
		seedK1:            k1,
		clock:             clock,
		shardCapacity:     shardCapacity,
		expireIntervalSec: expireIntervalSec,
		cooldownSec:       cooldownSec,
	}
	initSec := r.nowSec()
	for i := range r.shards {
		r.shards[i].lastRotateServerSec = initSec
	}
	return r
}

func (r *StrikeRegister) nowSec() int64 {
	if r.clock != nil {
		return r.clock.MonoUnixSec()
	}
	return common.MonoUnixSec()
}

func (r *StrikeRegister) shardFor(key StrikeKey) *strikeShard {
	return &r.shards[key[0]&(StrikeRegisterShards-1)]
}

// ComputeKey computes the 128-bit SipHash-2-4 strike key:
//
//	SipHash-2-4(processSeed128, [transportByte] || clientWireNonce[0:24] || clientHelloTag[0:16])
func (r *StrikeRegister) ComputeKey(transportByte uint8, clientWireNonce [24]byte, clientHelloTag [16]byte) StrikeKey {
	var buf [1 + 24 + 16]byte
	buf[0] = transportByte
	copy(buf[1:25], clientWireNonce[:])
	copy(buf[25:41], clientHelloTag[:])
	return StrikeKey(common.SipHash128(r.seedK0, r.seedK1, buf[:]))
}

// PreCheck performs a read-only check under the shard's RLock without mutating
// the register. It returns true if key has not been seen (handshake may proceed
// to Block B authentication), or false if key is a replay.
func (r *StrikeRegister) PreCheck(key StrikeKey) bool {
	s := r.shardFor(key)

	s.mu.RLock()
	if _, exists := s.current[key]; exists {
		s.mu.RUnlock()
		return false
	}
	if _, exists := s.previous[key]; exists {
		s.mu.RUnlock()
		return false
	}
	s.mu.RUnlock()
	return true
}

// CommitAndCheck0RTT atomically commits key after Flight-1 Block A and Block B
// have both authenticated.
//
// It returns committed=true if key was newly inserted (1-RTT handshake accepted),
// or committed=false if key was already present (replay, reject).
//
// When committed=true, allow0RTT is true iff the shard is not currently within
// the 300s monotonic-server-clock cooldown following a capacity eviction.
// When committed=false, allow0RTT is always false.
func (r *StrikeRegister) CommitAndCheck0RTT(key StrikeKey) (committed bool, allow0RTT bool) {
	s := r.shardFor(key)
	nowSec := r.nowSec()

	s.mu.Lock()
	if _, exists := s.current[key]; exists {
		s.mu.Unlock()
		return false, false
	}
	if _, exists := s.previous[key]; exists {
		s.mu.Unlock()
		return false, false
	}

	if nowSec-s.lastRotateServerSec >= r.expireIntervalSec {
		s.previous = s.current
		s.current = nil
		s.lastRotateServerSec = nowSec
	} else if len(s.current) >= r.shardCapacity {
		s.previous = s.current
		s.current = nil
		s.lastRotateServerSec = nowSec
		s.lastCapacityEvictServerSec = nowSec
		s.hasCapacityEvicted = true
	}

	if s.current == nil {
		s.current = make(map[StrikeKey]struct{})
	}
	s.current[key] = struct{}{}

	allow0RTT = !s.hasCapacityEvicted || (nowSec-s.lastCapacityEvictServerSec >= r.cooldownSec)
	s.mu.Unlock()
	return true, allow0RTT
}

// Size returns the total number of entries currently stored across all shards'
// current and previous tables.
func (r *StrikeRegister) Size() int {
	total := 0
	for i := range r.shards {
		s := &r.shards[i]
		s.mu.RLock()
		total += len(s.current) + len(s.previous)
		s.mu.RUnlock()
	}
	return total
}

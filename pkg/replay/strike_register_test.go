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
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/enfein/mieru/v3/pkg/common"
	"golang.org/x/sys/cpu"
)

func makeStrikeKeyForShard(shard uint64, seq uint64) StrikeKey {
	return StrikeKey{
		(seq << 6) | (shard & (StrikeRegisterShards - 1)),
		seq ^ 0x9e3779b97f4a7c15,
	}
}

func TestStrikeRegisterLayout(t *testing.T) {
	if StrikeRegisterShards != 64 {
		t.Fatalf("StrikeRegisterShards = %d, want 64", StrikeRegisterShards)
	}
	if StrikeShardCapacity != 16384 {
		t.Fatalf("StrikeShardCapacity = %d, want 16384", StrikeShardCapacity)
	}
	if StrikeExpireIntervalSec != 300 {
		t.Fatalf("StrikeExpireIntervalSec = %d, want 300", StrikeExpireIntervalSec)
	}
	if Strike0RTTCooldownSec != 300 {
		t.Fatalf("Strike0RTTCooldownSec = %d, want 300", Strike0RTTCooldownSec)
	}
	shardSize := unsafe.Sizeof(strikeShard{})
	padSize := unsafe.Sizeof(cpu.CacheLinePad{})
	if shardSize <= padSize {
		t.Fatalf("strikeShard size = %d, expected > CacheLinePad (%d)", shardSize, padSize)
	}
	if off := unsafe.Offsetof(StrikeRegister{}.shards); off < padSize {
		t.Fatalf("StrikeRegister.shards offset = %d, expected >= CacheLinePad (%d)", off, padSize)
	}
}

func TestStrikeRegisterComputeKey(t *testing.T) {
	sr := NewStrikeRegister()

	var nonce [24]byte
	var tag [16]byte
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	for i := range tag {
		tag[i] = byte(0x80 + i)
	}

	gotTCP := sr.ComputeKey(0x01, nonce, tag)

	var expectedInput [41]byte
	expectedInput[0] = 0x01
	copy(expectedInput[1:25], nonce[:])
	copy(expectedInput[25:41], tag[:])
	wantTCP := StrikeKey(common.SipHash128(sr.seedK0, sr.seedK1, expectedInput[:]))
	if gotTCP != wantTCP {
		t.Fatalf("ComputeKey(TCP) = %x, want %x", gotTCP, wantTCP)
	}

	// Transport byte domain separation (TCP 0x01 vs UDP 0x02).
	gotUDP := sr.ComputeKey(0x02, nonce, tag)
	if gotUDP == gotTCP {
		t.Fatalf("ComputeKey(UDP) == ComputeKey(TCP) = %x, want distinct keys", gotUDP)
	}

	// Different nonce or tag yields distinct key.
	nonce2 := nonce
	nonce2[23] ^= 0x01
	if sr.ComputeKey(0x01, nonce2, tag) == gotTCP {
		t.Fatalf("ComputeKey did not change when clientWireNonce flipped")
	}
	tag2 := tag
	tag2[15] ^= 0x01
	if sr.ComputeKey(0x01, nonce, tag2) == gotTCP {
		t.Fatalf("ComputeKey did not change when clientHelloTag flipped")
	}

	// Distinct instances use independent per-process CSPRNG seeds.
	sr2 := NewStrikeRegister()
	if sr2.ComputeKey(0x01, nonce, tag) == gotTCP {
		t.Fatalf("two independent StrikeRegisters produced identical StrikeKey")
	}
}

func TestStrikeRegisterPreCheckDoesNotMutate(t *testing.T) {
	var clk common.Clock
	clk.SetTime(time.Unix(1700000000, 0))
	sr := NewStrikeRegisterWithClock(&clk)

	key := makeStrikeKeyForShard(7, 1)

	// Repeated PreCheck calls simulate Block B authentication failures aborting
	// before CommitAndCheck0RTT: the slot must not be poisoned.
	for i := 0; i < 5; i++ {
		if !sr.PreCheck(key) {
			t.Fatalf("PreCheck attempt %d = false, want true", i)
		}
	}
	if sr.Size() != 0 {
		t.Fatalf("Size() after PreCheck = %d, want 0", sr.Size())
	}

	committed, allow0RTT := sr.CommitAndCheck0RTT(key)
	if !committed || !allow0RTT {
		t.Fatalf("CommitAndCheck0RTT() = (%v, %v), want (true, true)", committed, allow0RTT)
	}
	if sr.Size() != 1 {
		t.Fatalf("Size() after Commit = %d, want 1", sr.Size())
	}

	// Now both PreCheck and CommitAndCheck0RTT must reject replay.
	if sr.PreCheck(key) {
		t.Fatalf("PreCheck(replayed) = true, want false")
	}
	committed, allow0RTT = sr.CommitAndCheck0RTT(key)
	if committed || allow0RTT {
		t.Fatalf("CommitAndCheck0RTT(replayed) = (%v, %v), want (false, false)", committed, allow0RTT)
	}
}

func TestStrikeRegisterTimeRotation(t *testing.T) {
	var clk common.Clock
	clk.SetTime(time.Unix(1700000000, 0))
	sr := NewStrikeRegisterWithClock(&clk)

	k1 := makeStrikeKeyForShard(3, 1)
	k2 := makeStrikeKeyForShard(3, 2)
	k3 := makeStrikeKeyForShard(3, 3)

	if committed, allow0RTT := sr.CommitAndCheck0RTT(k1); !committed || !allow0RTT {
		t.Fatalf("commit k1 = (%v, %v), want (true, true)", committed, allow0RTT)
	}

	// Before 300s rotation: k1 is in current.
	clk.Advance(299 * time.Second)
	if sr.PreCheck(k1) {
		t.Fatalf("k1 should still be rejected at +299s")
	}

	// At +300s: committing k2 rotates k1 into previous.
	clk.Advance(1 * time.Second)
	if committed, allow0RTT := sr.CommitAndCheck0RTT(k2); !committed || !allow0RTT {
		t.Fatalf("commit k2 at +300s = (%v, %v), want (true, true)", committed, allow0RTT)
	}
	if sr.PreCheck(k1) {
		t.Fatalf("k1 in previous must still be rejected at +300s")
	}
	if committed, allow0RTT := sr.CommitAndCheck0RTT(k1); committed || allow0RTT {
		t.Fatalf("commit replay k1 in previous = (%v, %v), want (false, false)", committed, allow0RTT)
	}

	// At +599s (+299s since rotation): k1 is still in previous and rejected.
	clk.Advance(299 * time.Second)
	if sr.PreCheck(k1) {
		t.Fatalf("k1 must still be rejected at +599s")
	}

	// At +600s (+300s since rotation): k1 is still in previous until a fresh
	// commit triggers rotation, so replaying k1 must be rejected without rotating.
	clk.Advance(1 * time.Second)
	if sr.PreCheck(k1) {
		t.Fatalf("k1 still in previous must be rejected before rotation at +600s")
	}
	if committed, allow0RTT := sr.CommitAndCheck0RTT(k1); committed || allow0RTT {
		t.Fatalf("replay k1 before rotation at +600s = (%v, %v), want (false, false)", committed, allow0RTT)
	}
	if sr.PreCheck(k2) {
		t.Fatalf("k2 must still be rejected at +600s")
	}

	// Committing fresh k3 at +600s rotates previous (k1) out and moves current (k2) to previous.
	if committed, allow0RTT := sr.CommitAndCheck0RTT(k3); !committed || !allow0RTT {
		t.Fatalf("commit k3 at +600s = (%v, %v), want (true, true)", committed, allow0RTT)
	}
	if sr.PreCheck(k2) {
		t.Fatalf("k2 in previous must still be rejected after k3 commit")
	}
	if !sr.PreCheck(k1) {
		t.Fatalf("k1 should be evicted from previous after k3 rotation")
	}
	if committed, allow0RTT := sr.CommitAndCheck0RTT(k1); !committed || !allow0RTT {
		t.Fatalf("re-commit evicted k1 = (%v, %v), want (true, true)", committed, allow0RTT)
	}
}

func TestStrikeRegisterActiveShardPreservesSkewedReplayWindow(t *testing.T) {
	var clk common.Clock
	clk.SetTime(time.Unix(1700000000, 0))
	sr := NewStrikeRegisterWithClock(&clk)

	kLate := makeStrikeKeyForShard(4, 1)
	kRotate1 := makeStrikeKeyForShard(4, 2)
	kRotate2 := makeStrikeKeyForShard(4, 3)

	// Insert 1s before the first 300s rotation (t = +299s), simulating a valid
	// ClientHello with +120s client clock skew (timestamp valid until t = +539s,
	// plus 45s max TCP handshake deadline -> t = +584s).
	clk.Advance(299 * time.Second)
	if committed, allow0RTT := sr.CommitAndCheck0RTT(kLate); !committed || !allow0RTT {
		t.Fatalf("commit kLate = (%v, %v), want (true, true)", committed, allow0RTT)
	}

	// Active traffic on the shard at t = +300s rotates kLate into previous.
	clk.Advance(1 * time.Second)
	if committed, allow0RTT := sr.CommitAndCheck0RTT(kRotate1); !committed || !allow0RTT {
		t.Fatalf("commit kRotate1 at t=+300s = (%v, %v), want (true, true)", committed, allow0RTT)
	}

	// At t = +539s (+240s after kLate, end of ±120s window) and t = +584s (+285s,
	// end of ±120s window + 45s TCP handshake deadline), kLate must remain rejected.
	clk.Advance(239 * time.Second)
	if sr.PreCheck(kLate) {
		t.Fatalf("kLate must still be rejected at t=+539s")
	}
	if committed, allow0RTT := sr.CommitAndCheck0RTT(kLate); committed || allow0RTT {
		t.Fatalf("CommitAndCheck0RTT(kLate) at t=+539s = (%v, %v), want (false, false)", committed, allow0RTT)
	}

	clk.Advance(45 * time.Second)
	if sr.PreCheck(kLate) {
		t.Fatalf("kLate must still be rejected at t=+584s")
	}

	// At t = +599s (+299s since rotation), kLate is still in previous.
	clk.Advance(15 * time.Second)
	if sr.PreCheck(kLate) {
		t.Fatalf("kLate must still be rejected at t=+599s")
	}

	// Only at t = +600s (+300s since rotation) does a fresh commit evict kLate.
	clk.Advance(1 * time.Second)
	if committed, allow0RTT := sr.CommitAndCheck0RTT(kRotate2); !committed || !allow0RTT {
		t.Fatalf("commit kRotate2 at t=+600s = (%v, %v), want (true, true)", committed, allow0RTT)
	}
	if !sr.PreCheck(kLate) {
		t.Fatalf("kLate should be evicted after second rotation at t=+600s")
	}
}

func TestStrikeRegisterIdleShardPreservesReplayProtection(t *testing.T) {
	var clk common.Clock
	clk.SetTime(time.Unix(1700000000, 0))
	sr := NewStrikeRegisterWithClock(&clk)

	kLate := makeStrikeKeyForShard(11, 1)
	kOther := makeStrikeKeyForShard(11, 2)
	kFinal := makeStrikeKeyForShard(11, 3)

	// Insert near the end of the first 300s epoch (t = +299s), e.g. a valid
	// ClientHello with +120s client clock skew (timestamp valid until t = +539s).
	clk.Advance(299 * time.Second)
	if committed, allow0RTT := sr.CommitAndCheck0RTT(kLate); !committed || !allow0RTT {
		t.Fatalf("commit kLate = (%v, %v), want (true, true)", committed, allow0RTT)
	}

	// Advance to t = +600s (elapsed = 2*300s since init):
	// replaying kLate on an idle shard must still be rejected without rotating.
	clk.Advance(301 * time.Second)
	if sr.PreCheck(kLate) {
		t.Fatalf("kLate at t=+600s must still be rejected")
	}
	if committed, allow0RTT := sr.CommitAndCheck0RTT(kLate); committed || allow0RTT {
		t.Fatalf("CommitAndCheck0RTT(kLate) at t=+600s = (%v, %v), want (false, false)", committed, allow0RTT)
	}

	// A distinct key committing at t = +600s performs a single rotation
	// (current -> previous), preserving kLate in previous instead of wiping it.
	if committed, allow0RTT := sr.CommitAndCheck0RTT(kOther); !committed || !allow0RTT {
		t.Fatalf("commit kOther at t=+600s = (%v, %v), want (true, true)", committed, allow0RTT)
	}
	if sr.PreCheck(kLate) {
		t.Fatalf("kLate moved to previous at t=+600s must still be rejected")
	}
	if committed, allow0RTT := sr.CommitAndCheck0RTT(kLate); committed || allow0RTT {
		t.Fatalf("CommitAndCheck0RTT(kLate) after single rotation = (%v, %v), want (false, false)", committed, allow0RTT)
	}

	// Even at t = +899s (+299s since rotation), kLate remains rejected.
	clk.Advance(299 * time.Second)
	if sr.PreCheck(kLate) {
		t.Fatalf("kLate at t=+899s must still be rejected")
	}

	// At t = +900s (+300s since rotation), committing kFinal rotates kLate out of previous.
	clk.Advance(1 * time.Second)
	if committed, allow0RTT := sr.CommitAndCheck0RTT(kFinal); !committed || !allow0RTT {
		t.Fatalf("commit kFinal at t=+900s = (%v, %v), want (true, true)", committed, allow0RTT)
	}
	if !sr.PreCheck(kLate) {
		t.Fatalf("kLate should be evicted after second rotation at t=+900s")
	}
}

func TestStrikeRegisterCapacityEvictionAnd0RTTCooldown(t *testing.T) {
	var clk common.Clock
	clk.SetTime(time.Unix(1700000000, 0))
	const capPerShard = 8
	sr := newStrikeRegister(&clk, capPerShard, StrikeExpireIntervalSec, Strike0RTTCooldownSec)

	const targetShard = 5
	const otherShard = 6

	// Fill targetShard to exact capacity.
	for i := uint64(0); i < capPerShard; i++ {
		k := makeStrikeKeyForShard(targetShard, i)
		committed, allow0RTT := sr.CommitAndCheck0RTT(k)
		if !committed || !allow0RTT {
			t.Fatalf("commit #%d = (%v, %v), want (true, true)", i, committed, allow0RTT)
		}
	}

	// Replaying an existing key at full capacity must NOT trigger capacity eviction or cooldown.
	clk.Advance(10 * time.Second)
	dupKey := makeStrikeKeyForShard(targetShard, 0)
	if committed, allow0RTT := sr.CommitAndCheck0RTT(dupKey); committed || allow0RTT {
		t.Fatalf("replay at full capacity = (%v, %v), want (false, false)", committed, allow0RTT)
	}
	if sr.shards[targetShard].hasCapacityEvicted {
		t.Fatalf("replay at full capacity must not trigger capacity eviction")
	}

	// Next distinct key triggers capacity rotation: 1-RTT accepted, 0-RTT disabled.
	overflowKey := makeStrikeKeyForShard(targetShard, capPerShard)
	committed, allow0RTT := sr.CommitAndCheck0RTT(overflowKey)
	if !committed || allow0RTT {
		t.Fatalf("overflow commit = (%v, %v), want (true, false)", committed, allow0RTT)
	}

	// Keys from the rotated-out current table are now in previous and still rejected.
	if sr.PreCheck(dupKey) {
		t.Fatalf("dupKey in previous after capacity rotation must still be rejected")
	}

	// Other shards remain unaffected and continue accepting 0-RTT.
	otherKey := makeStrikeKeyForShard(otherShard, 1)
	if c, a := sr.CommitAndCheck0RTT(otherKey); !c || !a {
		t.Fatalf("otherShard commit = (%v, %v), want (true, true)", c, a)
	}

	// At +240s (end of ±120s clock window): 0-RTT cooldown MUST still be active (< 300s).
	clk.Advance(240 * time.Second)
	kAfter240 := makeStrikeKeyForShard(targetShard, capPerShard+1)
	if c, a := sr.CommitAndCheck0RTT(kAfter240); !c || a {
		t.Fatalf("commit at +240s after capacity eviction = (%v, %v), want (true, false)", c, a)
	}

	// At +299s: 0-RTT still disabled (covers +45s TCP handshake deadline margin).
	clk.Advance(59 * time.Second)
	kAfter299 := makeStrikeKeyForShard(targetShard, capPerShard+2)
	if c, a := sr.CommitAndCheck0RTT(kAfter299); !c || a {
		t.Fatalf("commit at +299s after capacity eviction = (%v, %v), want (true, false)", c, a)
	}

	// At +300s: 0-RTT resumes automatically.
	clk.Advance(1 * time.Second)
	kAfter300 := makeStrikeKeyForShard(targetShard, capPerShard+3)
	if c, a := sr.CommitAndCheck0RTT(kAfter300); !c || !a {
		t.Fatalf("commit at +300s after capacity eviction = (%v, %v), want (true, true)", c, a)
	}
}

func TestStrikeRegisterTimeRotationBeatsCapacity(t *testing.T) {
	var clk common.Clock
	clk.SetTime(time.Unix(1700000000, 0))
	const capPerShard = 4
	sr := newStrikeRegister(&clk, capPerShard, StrikeExpireIntervalSec, Strike0RTTCooldownSec)

	for i := uint64(0); i < capPerShard; i++ {
		if c, a := sr.CommitAndCheck0RTT(makeStrikeKeyForShard(2, i)); !c || !a {
			t.Fatalf("commit %d = (%v, %v), want (true, true)", i, c, a)
		}
	}

	// Advance past 300s before the next insert: time rotation occurs first,
	// so capacity eviction must NOT trigger 0-RTT cooldown.
	clk.Advance(300 * time.Second)
	if c, a := sr.CommitAndCheck0RTT(makeStrikeKeyForShard(2, capPerShard)); !c || !a {
		t.Fatalf("commit after 300s time rotation = (%v, %v), want (true, true)", c, a)
	}
	if sr.shards[2].hasCapacityEvicted {
		t.Fatalf("time rotation must not set hasCapacityEvicted")
	}
}

func TestStrikeRegisterBackwardClockFailsClosed(t *testing.T) {
	var clk common.Clock
	clk.SetTime(time.Unix(1700000000, 0))
	sr := newStrikeRegister(&clk, 2, StrikeExpireIntervalSec, Strike0RTTCooldownSec)

	k0 := makeStrikeKeyForShard(9, 0)
	k1 := makeStrikeKeyForShard(9, 1)
	k2 := makeStrikeKeyForShard(9, 2)
	k3 := makeStrikeKeyForShard(9, 3)

	sr.CommitAndCheck0RTT(k0)
	sr.CommitAndCheck0RTT(k1)
	// Trigger capacity eviction at t = 1700000000.
	if c, a := sr.CommitAndCheck0RTT(k2); !c || a {
		t.Fatalf("evicting commit = (%v, %v), want (true, false)", c, a)
	}

	// Simulate a skewed backward clock step (e.g. -120s): replay detection and
	// 0-RTT cooldown must both fail closed.
	clk.Advance(-120 * time.Second)
	if sr.PreCheck(k0) || sr.PreCheck(k2) {
		t.Fatalf("PreCheck must not expire entries when clock moves backward")
	}
	if c, a := sr.CommitAndCheck0RTT(k3); !c || a {
		t.Fatalf("commit after backward clock step = (%v, %v), want (true, false)", c, a)
	}
}

func TestStrikeRegisterDefaultShardCapacityEviction(t *testing.T) {
	var clk common.Clock
	clk.SetTime(time.Unix(1700000000, 0))
	sr := NewStrikeRegisterWithClock(&clk)

	const shard = 0
	for i := uint64(0); i < StrikeShardCapacity; i++ {
		c, a := sr.CommitAndCheck0RTT(makeStrikeKeyForShard(shard, i))
		if !c || !a {
			t.Fatalf("commit %d = (%v, %v), want (true, true)", i, c, a)
		}
	}
	// Entry #16384 triggers capacity rotation and disables 0-RTT on shard 0.
	c, a := sr.CommitAndCheck0RTT(makeStrikeKeyForShard(shard, StrikeShardCapacity))
	if !c || a {
		t.Fatalf("commit %d = (%v, %v), want (true, false)", StrikeShardCapacity, c, a)
	}
	if sr.Size() != StrikeShardCapacity+1 {
		t.Fatalf("Size() = %d, want %d", sr.Size(), StrikeShardCapacity+1)
	}
}

func TestStrikeRegisterConcurrentSameKeyAndEviction(t *testing.T) {
	var clk common.Clock
	clk.SetTime(time.Unix(1700000000, 0))
	sr := newStrikeRegister(&clk, 32, StrikeExpireIntervalSec, Strike0RTTCooldownSec)

	// Part 1: 32 goroutines racing on the exact same StrikeKey -> exactly 1 commits.
	raceKey := makeStrikeKeyForShard(15, 999999)
	const workers = 32
	var start sync.WaitGroup
	start.Add(1)
	var done sync.WaitGroup
	done.Add(workers)
	var commits atomic.Int32
	for i := 0; i < workers; i++ {
		go func() {
			defer done.Done()
			start.Wait()
			_ = sr.PreCheck(raceKey)
			if c, _ := sr.CommitAndCheck0RTT(raceKey); c {
				commits.Add(1)
			}
		}()
	}
	start.Done()
	done.Wait()
	if got := commits.Load(); got != 1 {
		t.Fatalf("concurrent commits of same key = %d, want 1", got)
	}

	// Part 2: concurrent flood across shards triggering capacity evictions under -race.
	const perWorker = 200
	var floodDone sync.WaitGroup
	floodDone.Add(workers)
	var totalCommitted atomic.Int64
	var sawCooldown atomic.Bool
	for w := 0; w < workers; w++ {
		w := uint64(w)
		go func() {
			defer floodDone.Done()
			for i := uint64(0); i < perWorker; i++ {
				shard := (w + i) & 3 // Concentrate into 4 shards to guarantee eviction.
				k := makeStrikeKeyForShard(shard, (w+1)*10000+i)
				_ = sr.PreCheck(k)
				c, allow0RTT := sr.CommitAndCheck0RTT(k)
				if c {
					totalCommitted.Add(1)
					if !allow0RTT {
						sawCooldown.Store(true)
					}
				}
			}
		}()
	}
	floodDone.Wait()

	if got := totalCommitted.Load(); got != workers*perWorker {
		t.Fatalf("totalCommitted = %d, want %d", got, workers*perWorker)
	}
	if !sawCooldown.Load() {
		t.Fatalf("expected concurrent shard flood to trigger 0-RTT cooldown")
	}
}

func TestStrikeRegisterDefaultRealClock(t *testing.T) {
	sr := NewStrikeRegister()
	var nonce [24]byte
	var tag [16]byte
	nonce[0] = 0x42
	tag[0] = 0x99

	key := sr.ComputeKey(0x01, nonce, tag)
	if !sr.PreCheck(key) {
		t.Fatalf("PreCheck(fresh) = false, want true")
	}
	if c, a := sr.CommitAndCheck0RTT(key); !c || !a {
		t.Fatalf("CommitAndCheck0RTT(fresh) = (%v, %v), want (true, true)", c, a)
	}
	if sr.PreCheck(key) {
		t.Fatalf("PreCheck(duplicate) = true, want false")
	}
}

func BenchmarkStrikeRegisterComputeKey(b *testing.B) {
	sr := NewStrikeRegister()
	var nonce [24]byte
	var tag [16]byte
	for i := range nonce {
		nonce[i] = byte(i)
	}
	for i := range tag {
		tag[i] = byte(i + 32)
	}
	var sink StrikeKey
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		nonce[0] = byte(i)
		sink = sr.ComputeKey(0x01, nonce, tag)
	}
	_ = sink
}

func BenchmarkStrikeRegisterPreCheckMiss(b *testing.B) {
	var clk common.Clock
	clk.SetTime(time.Unix(1700000000, 0))
	sr := NewStrikeRegisterWithClock(&clk)
	// Populate shards so maps are non-empty.
	for s := uint64(0); s < StrikeRegisterShards; s++ {
		for j := uint64(0); j < 64; j++ {
			sr.CommitAndCheck0RTT(makeStrikeKeyForShard(s, j))
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		k := makeStrikeKeyForShard(uint64(i), uint64(i)+1000)
		if !sr.PreCheck(k) {
			b.Fatal("unexpected hit")
		}
	}
}

func BenchmarkStrikeRegisterPreCheckHit(b *testing.B) {
	var clk common.Clock
	clk.SetTime(time.Unix(1700000000, 0))
	sr := NewStrikeRegisterWithClock(&clk)
	var keys [StrikeRegisterShards]StrikeKey
	for s := uint64(0); s < StrikeRegisterShards; s++ {
		keys[s] = makeStrikeKeyForShard(s, 1)
		sr.CommitAndCheck0RTT(keys[s])
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if sr.PreCheck(keys[i&(StrikeRegisterShards-1)]) {
			b.Fatal("unexpected miss")
		}
	}
}

func BenchmarkStrikeRegisterCommitDuplicate(b *testing.B) {
	var clk common.Clock
	clk.SetTime(time.Unix(1700000000, 0))
	sr := NewStrikeRegisterWithClock(&clk)
	var keys [StrikeRegisterShards]StrikeKey
	for s := uint64(0); s < StrikeRegisterShards; s++ {
		keys[s] = makeStrikeKeyForShard(s, 1)
		sr.CommitAndCheck0RTT(keys[s])
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c, _ := sr.CommitAndCheck0RTT(keys[i&(StrikeRegisterShards-1)])
		if c {
			b.Fatal("unexpected commit of duplicate")
		}
	}
}

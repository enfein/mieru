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
	"math"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSlidingWindowZeroAndPreCheckNoMutate(t *testing.T) {
	var w SlidingWindow
	if w.MaxPktNum() != 0 {
		t.Fatalf("initial MaxPktNum() = %d, want 0", w.MaxPktNum())
	}
	if w.PreCheck(0) {
		t.Fatalf("PreCheck(0) = true, want false")
	}
	if w.Commit(0) {
		t.Fatalf("Commit(0) = true, want false")
	}

	// PreCheck must not mutate state (simulating AEAD failure before Commit).
	if !w.PreCheck(5) {
		t.Fatalf("PreCheck(5) = false, want true")
	}
	if w.MaxPktNum() != 0 {
		t.Fatalf("MaxPktNum() after PreCheck = %d, want 0", w.MaxPktNum())
	}
	if !w.Commit(5) {
		t.Fatalf("Commit(5) = false, want true")
	}
	if w.MaxPktNum() != 5 {
		t.Fatalf("MaxPktNum() = %d, want 5", w.MaxPktNum())
	}
	if w.PreCheck(5) || w.Commit(5) {
		t.Fatalf("duplicate pktNum 5 should be rejected")
	}

	w.Reset()
	if w.MaxPktNum() != 0 {
		t.Fatalf("MaxPktNum() after Reset = %d, want 0", w.MaxPktNum())
	}
	if !w.PreCheck(5) || !w.Commit(5) {
		t.Fatalf("pktNum 5 should be accepted again after Reset")
	}
}

func TestSlidingWindowExactBoundaries(t *testing.T) {
	t.Run("max_256_allows_1", func(t *testing.T) {
		w := NewSlidingWindow()
		if !w.Commit(256) {
			t.Fatalf("Commit(256) failed")
		}
		if w.PreCheck(0) {
			t.Fatalf("PreCheck(0) = true, want false")
		}
		// 1 + 256 = 257 > 256 -> inside window (delta = 255).
		if !w.PreCheck(1) || !w.Commit(1) {
			t.Fatalf("pktNum 1 should be accepted when maxPktNum=256")
		}
		if w.PreCheck(1) || w.Commit(1) {
			t.Fatalf("pktNum 1 replay should be rejected")
		}
	})

	t.Run("max_257_rejects_1_allows_2", func(t *testing.T) {
		w := NewSlidingWindow()
		if !w.Commit(257) {
			t.Fatalf("Commit(257) failed")
		}
		// 1 + 256 <= 257 -> behind window.
		if w.PreCheck(1) || w.Commit(1) {
			t.Fatalf("pktNum 1 must be rejected when maxPktNum=257")
		}
		// 2 + 256 = 258 > 257 -> oldest valid slot (delta = 255).
		if !w.PreCheck(2) || !w.Commit(2) {
			t.Fatalf("pktNum 2 must be accepted when maxPktNum=257")
		}
		if w.PreCheck(2) || w.Commit(2) {
			t.Fatalf("pktNum 2 replay must be rejected")
		}
	})

	t.Run("reverse_256_packets", func(t *testing.T) {
		w := NewSlidingWindow()
		for p := uint64(256); p >= 1; p-- {
			if !w.PreCheck(p) || !w.Commit(p) {
				t.Fatalf("reverse packet %d rejected", p)
			}
		}
		for p := uint64(1); p <= 256; p++ {
			if w.PreCheck(p) || w.Commit(p) {
				t.Fatalf("replayed packet %d accepted", p)
			}
		}
	})
}

func TestSlidingWindowShiftWordBoundaries(t *testing.T) {
	shifts := []uint64{1, 2, 31, 63, 64, 65, 127, 128, 129, 191, 192, 193, 254, 255, 256, 257, 1000}

	for _, shift := range shifts {
		w := NewSlidingWindow()
		// Seed a sparse pattern across all 4 words: base max = 300.
		seen := map[uint64]bool{
			300: true,
			299: true,
			237: true, // delta 63
			236: true, // delta 64
			235: true, // delta 65
			172: true, // delta 128
			108: true, // delta 192
			46:  true, // delta 254
			45:  true, // delta 255
		}
		// Commit 300 first, then the remaining historical packets.
		if !w.Commit(300) {
			t.Fatalf("shift=%d: Commit(300) failed", shift)
		}
		for p := range seen {
			if p == 300 {
				continue
			}
			if !w.Commit(p) {
				t.Fatalf("shift=%d: seed Commit(%d) failed", shift, p)
			}
		}

		newMax := 300 + shift
		if !w.PreCheck(newMax) || !w.Commit(newMax) {
			t.Fatalf("shift=%d: Commit(%d) failed", shift, newMax)
		}
		seen[newMax] = true

		// Verify every packet around the entire window against the oracle.
		start := uint64(1)
		if newMax > 300 {
			start = newMax - 300
		}
		for p := start; p <= newMax; p++ {
			want := !seen[p] && (newMax-p < SlidingWindowSize)
			got := w.PreCheck(p)
			if got != want {
				t.Fatalf("shift=%d: PreCheck(%d) with max=%d = %v, want %v", shift, p, newMax, got, want)
			}
		}
	}
}

func TestSlidingWindowNearMaxUint64NoOverflow(t *testing.T) {
	w := NewSlidingWindow()
	base := uint64(math.MaxUint64) - 300

	if !w.Commit(base) {
		t.Fatalf("Commit(base) failed")
	}
	if !w.Commit(math.MaxUint64) {
		t.Fatalf("Commit(MaxUint64) failed")
	}
	if w.MaxPktNum() != math.MaxUint64 {
		t.Fatalf("MaxPktNum() = %d, want MaxUint64", w.MaxPktNum())
	}

	oldestAllowed := uint64(math.MaxUint64) - 255
	tooOld := oldestAllowed - 1
	if w.PreCheck(tooOld) || w.Commit(tooOld) {
		t.Fatalf("tooOld (%d) must be rejected without overflow", tooOld)
	}
	if !w.PreCheck(oldestAllowed) || !w.Commit(oldestAllowed) {
		t.Fatalf("oldestAllowed (%d) must be accepted without overflow", oldestAllowed)
	}
	if w.PreCheck(math.MaxUint64) || w.Commit(math.MaxUint64) {
		t.Fatalf("duplicate MaxUint64 must be rejected")
	}
}

func TestSlidingWindowDifferentialModel(t *testing.T) {
	w := NewSlidingWindow()
	oracleSeen := make(map[uint64]bool)
	var oracleMax uint64

	oracleCheck := func(p uint64) bool {
		if p == 0 {
			return false
		}
		if p > oracleMax {
			return true
		}
		if oracleMax-p >= SlidingWindowSize {
			return false
		}
		return !oracleSeen[p]
	}

	// Deterministic LCG for reproducible differential fuzzing.
	var state uint64 = 0x123456789abcdef0
	nextU64 := func() uint64 {
		state = state*6364136223846793005 + 1442695040888963407
		return state
	}

	for step := 0; step < 20000; step++ {
		var p uint64
		r := nextU64() % 100
		switch {
		case r < 2:
			p = 0
		case r < 40:
			// In-order or small forward step.
			p = oracleMax + 1 + (nextU64() % 5)
		case r < 85:
			// Out-of-order / duplicate around window boundary.
			back := nextU64() % 300
			if oracleMax > back {
				p = oracleMax - back
			} else {
				p = 1
			}
		case r < 95:
			// Medium jump crossing 64/128/192/256 boundaries.
			p = oracleMax + 1 + (nextU64() % 320)
		default:
			// Large jump (> 256).
			p = oracleMax + 256 + (nextU64() % 5000)
		}

		want := oracleCheck(p)
		gotPre := w.PreCheck(p)
		if gotPre != want {
			t.Fatalf("step %d: PreCheck(%d) = %v, want %v (max=%d)", step, p, gotPre, want, oracleMax)
		}

		// Simulate 20% AEAD failures (PreCheck only, no Commit).
		if nextU64()%5 == 0 {
			continue
		}

		gotCommit := w.Commit(p)
		if gotCommit != want {
			t.Fatalf("step %d: Commit(%d) = %v, want %v (max=%d)", step, p, gotCommit, want, oracleMax)
		}
		if want {
			oracleSeen[p] = true
			if p > oracleMax {
				oracleMax = p
			}
		}
		if w.MaxPktNum() != oracleMax {
			t.Fatalf("step %d: MaxPktNum() = %d, want %d", step, w.MaxPktNum(), oracleMax)
		}
	}
}

func TestSlidingWindowConcurrentRace(t *testing.T) {
	w := NewSlidingWindow()

	const workers = 16
	const totalPkts = 2000
	var committed [totalPkts + 1]atomic.Int32
	var wg sync.WaitGroup
	wg.Add(workers)

	for g := 0; g < workers; g++ {
		g := g
		go func() {
			defer wg.Done()
			// Process packets in overlapping chunks so goroutines race on both
			// identical packet numbers and sliding window advancement.
			for p := uint64(1); p <= totalPkts; p++ {
				target := p
				if (p+uint64(g))%7 == 0 && p > 3 {
					target = p - 3
				}
				if w.PreCheck(target) {
					if w.Commit(target) {
						committed[target].Add(1)
					}
				}
			}
		}()
	}
	wg.Wait()

	for p := 1; p <= totalPkts; p++ {
		if c := committed[p].Load(); c > 1 {
			t.Fatalf("pktNum %d committed %d times, want <= 1", p, c)
		}
	}
	if w.MaxPktNum() != totalPkts {
		t.Fatalf("MaxPktNum() = %d, want %d", w.MaxPktNum(), totalPkts)
	}
}

func BenchmarkSlidingWindowPreCheckInOrder(b *testing.B) {
	w := NewSlidingWindow()
	w.Commit(1000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !w.PreCheck(1001) {
			b.Fatal("unexpected reject")
		}
	}
}

func BenchmarkSlidingWindowPreCheckInWindow(b *testing.B) {
	w := NewSlidingWindow()
	w.Commit(1000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !w.PreCheck(900) {
			b.Fatal("unexpected reject")
		}
	}
}

func BenchmarkSlidingWindowCommitInOrder(b *testing.B) {
	w := NewSlidingWindow()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !w.Commit(uint64(i + 1)) {
			b.Fatal("unexpected reject")
		}
	}
}

func BenchmarkSlidingWindowCommitOutOfOrder(b *testing.B) {
	w := NewSlidingWindow()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Alternate (2k+2, 2k+1) so every second packet commits inside the window.
		var p uint64
		if i&1 == 0 {
			p = uint64(i + 2)
		} else {
			p = uint64(i)
		}
		if !w.Commit(p) {
			b.Fatalf("unexpected reject at i=%d p=%d", i, p)
		}
	}
}

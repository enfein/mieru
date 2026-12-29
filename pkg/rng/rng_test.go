// Copyright (C) 2021  mieru authors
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

package rng

import (
	"bytes"
	"fmt"
	"math"
	"math/bits"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestIntnScaleDown(t *testing.T) {
	numbers := make([]int, 10)
	for i := 0; i < 100000; i++ {
		n := Intn(10)
		if n < 0 || n >= 10 {
			t.Fatalf("Intn(10) = %d, out of [0, 10)", n)
		}
		numbers[n] += 1
	}
	for i := 0; i+1 < 10; i++ {
		if numbers[i] < numbers[i+1] {
			t.Errorf("unexpected scale down: numbers[%d]=%d should >= numbers[%d]=%d", i, numbers[i], i+1, numbers[i+1])
		}
	}
}

func TestIntnEdgeCases(t *testing.T) {
	if got := Intn(0); got != 0 {
		t.Errorf("Intn(0) = %d, want 0", got)
	}
	if got := Intn(1); got != 0 {
		t.Errorf("Intn(1) = %d, want 0", got)
	}
	if got := Int63n(0); got != 0 {
		t.Errorf("Int63n(0) = %d, want 0", got)
	}
	if got := Int63n(1); got != 0 {
		t.Errorf("Int63n(1) = %d, want 0", got)
	}
	if got := IntRange(7, 7); got != 7 {
		t.Errorf("IntRange(7, 7) = %d, want 7", got)
	}
	if got := IntRange64(7, 7); got != 7 {
		t.Errorf("IntRange64(7, 7) = %d, want 7", got)
	}
	for i := 0; i < 1000; i++ {
		v := Int63n(math.MaxInt64)
		if v < 0 || v >= math.MaxInt64 {
			t.Fatalf("Int63n(MaxInt64) = %d, out of range", v)
		}
	}

	expectPanic := func(name string, fn func()) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("%s did not panic", name)
				}
			}()
			fn()
		})
	}
	expectPanic("Intn(-1)", func() { Intn(-1) })
	expectPanic("Int63n(-1)", func() { Int63n(-1) })
}

func TestRandTime(t *testing.T) {
	oneHour := time.Hour
	begin := time.Now()
	end := begin.Add(oneHour)
	randTime := RandTime(begin, end)
	if randTime.Before(begin) || randTime.After(end) {
		t.Errorf("generated rand time is out of range")
	}
}

func TestUint32WithBits(t *testing.T) {
	for n := 0; n <= 32; n++ {
		for i := 0; i < 100; i++ {
			got := Uint32WithBits(n)
			if count := bits.OnesCount32(got); count != n {
				t.Fatalf("Uint32WithBits(%d) returned %032b with %d bits set", n, got, count)
			}
		}
	}
}

func TestUint32WithBitsPanic(t *testing.T) {
	for _, n := range []int{-1, 33} {
		t.Run("n="+strconv.Itoa(n), func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("Uint32WithBits(%d) did not panic", n)
				}
			}()
			Uint32WithBits(n)
		})
	}
}

func TestFixedInt(t *testing.T) {
	v := FixedInt(256, "test")
	v2 := FixedInt(256, "test")
	if v2 != v {
		t.Errorf("FixedInt() = %d, want %d", v2, v)
	}
}

func TestFixedIntPerHost(t *testing.T) {
	cacheSize := func() int {
		size := 0
		fixedV.Range(func(key, value any) bool {
			size++
			return true
		})
		return size
	}

	prevSize := cacheSize()
	v := FixedIntVH(256)
	v2 := FixedIntVH(256)
	if v2 != v {
		t.Errorf("FixedIntPerHost() = %d, want %d", v2, v)
	}
	nextSize := cacheSize()
	if nextSize > prevSize+1 {
		t.Errorf("The cache size can only increase by 1")
	}
}

func TestReadBytes(t *testing.T) {
	ReadBytes(nil)
	ReadBytes([]byte{})

	sizes := []int{1, 3, 7, 16, 24, 32, 64, 512, csprngBufSize - 1, csprngBufSize, csprngBufSize + 137}
	for _, sz := range sizes {
		t.Run("len="+strconv.Itoa(sz), func(t *testing.T) {
			a := make([]byte, sz)
			b := make([]byte, sz)
			ReadBytes(a)
			ReadBytes(b)
			if sz >= 16 {
				if bytes.Equal(a, make([]byte, sz)) {
					t.Fatalf("ReadBytes(%d) returned all zeros", sz)
				}
				if bytes.Equal(a, b) {
					t.Fatalf("two consecutive ReadBytes(%d) calls returned identical output", sz)
				}
			} else {
				zeros := make([]byte, sz)
				var sawNonZero, sawDiff bool
				for i := 0; i < 32; i++ {
					ReadBytes(b)
					if !bytes.Equal(b, zeros) {
						sawNonZero = true
					}
					if !bytes.Equal(b, a) {
						sawDiff = true
					}
				}
				if !sawNonZero || !sawDiff {
					t.Fatalf("ReadBytes(%d) produced degenerate output across 32 draws", sz)
				}
			}
		})
	}
}

func TestCSPRNGZeroingAndReseed(t *testing.T) {
	g := &csprng{pos: csprngBufSize}

	// Verify consumed bytes are zeroed after read, uint32, and uint64.
	var tmp [17]byte
	g.read(tmp[:])
	for i := 0; i < 17; i++ {
		if g.buf[i] != 0 {
			t.Fatalf("g.buf[%d] = %d, want 0 after read", i, g.buf[i])
		}
	}

	posBefore := g.pos
	_ = g.uint32()
	for i := posBefore; i < posBefore+4; i++ {
		if g.buf[i] != 0 {
			t.Fatalf("g.buf[%d] = %d, want 0 after uint32", i, g.buf[i])
		}
	}

	posBefore = g.pos
	_ = g.uint64()
	for i := posBefore; i < posBefore+8; i++ {
		if g.buf[i] != 0 {
			t.Fatalf("g.buf[%d] = %d, want 0 after uint64", i, g.buf[i])
		}
	}

	// Force reseed threshold and verify cipher instance is replaced.
	firstCipher := g.cipher
	g.bytesUntilReseed = 0
	g.pos = len(g.buf)
	_ = g.uint64()
	if g.cipher == firstCipher {
		t.Fatal("expected csprng to reseed and replace cipher when bytesUntilReseed <= 0")
	}
	if g.bytesUntilReseed != csprngReseedBytes-csprngBufSize {
		t.Fatalf("bytesUntilReseed = %d, want %d", g.bytesUntilReseed, csprngReseedBytes-csprngBufSize)
	}
}

func TestUintAndNonZero(t *testing.T) {
	var or32 uint32
	var and32 uint32 = math.MaxUint32
	for i := 0; i < 1000; i++ {
		v := Uint32()
		or32 |= v
		and32 &= v
		if nz := NonZeroUint32(); nz == 0 {
			t.Fatal("NonZeroUint32() returned 0")
		}
	}
	if or32 != math.MaxUint32 || and32 != 0 {
		t.Errorf("Uint32() bit coverage looks biased: or=%08x and=%08x", or32, and32)
	}

	var or64 uint64
	var and64 uint64 = math.MaxUint64
	for i := 0; i < 1000; i++ {
		v := Uint64()
		or64 |= v
		and64 &= v
		if nz := NonZeroUint64(); nz == 0 {
			t.Fatal("NonZeroUint64() returned 0")
		}
	}
	if or64 != math.MaxUint64 || and64 != 0 {
		t.Errorf("Uint64() bit coverage looks biased: or=%016x and=%016x", or64, and64)
	}
}

func TestUniformIntn(t *testing.T) {
	cases := []int{1, 2, 3, 7, 8, 10, 255, 256, 1000}
	for _, n := range cases {
		t.Run("n="+strconv.Itoa(n), func(t *testing.T) {
			for i := 0; i < 1000; i++ {
				v := UniformIntn(n)
				if v < 0 || v >= n {
					t.Fatalf("UniformIntn(%d) = %d, out of [0, %d)", n, v, n)
				}
			}
		})
	}

	// Uniformity sanity check on both power-of-2 and non-power-of-2 moduli.
	for _, mod := range []int{8, 10} {
		const draws = 100000
		counts := make([]int, mod)
		for i := 0; i < draws; i++ {
			counts[UniformIntn(mod)]++
		}
		expected := float64(draws) / float64(mod)
		var chiSq float64
		for _, c := range counts {
			diff := float64(c) - expected
			chiSq += diff * diff / expected
		}
		// For df <= 9, chi^2 > 50 has p < 1e-7.
		if chiSq > 50 {
			t.Errorf("UniformIntn(%d) failed uniformity check: chiSq=%.2f counts=%v", mod, chiSq, counts)
		}
	}

	for _, bad := range []int{0, -1, math.MinInt} {
		t.Run("panic_"+strconv.Itoa(bad), func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("UniformIntn(%d) did not panic", bad)
				}
			}()
			UniformIntn(bad)
		})
	}
}

func TestUniformInt63n(t *testing.T) {
	cases := []int64{1, 2, 7, 1000, math.MaxInt64}
	for _, n := range cases {
		for i := 0; i < 500; i++ {
			v := UniformInt63n(n)
			if v < 0 || v >= n {
				t.Fatalf("UniformInt63n(%d) = %d, out of [0, %d)", n, v, n)
			}
		}
	}

	for _, bad := range []int64{0, -1, math.MinInt64} {
		t.Run("panic_"+strconv.FormatInt(bad, 10), func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("UniformInt63n(%d) did not panic", bad)
				}
			}()
			UniformInt63n(bad)
		})
	}
}

func TestUniformIntRange(t *testing.T) {
	cases := []struct {
		name string
		m, n int
	}{
		{"single_zero", 0, 1},
		{"single_neg", -5, -4},
		{"positive", 16, 161},
		{"cross_zero", -10, 10},
		{"full_span", math.MinInt, math.MaxInt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 500; i++ {
				v := UniformIntRange(tc.m, tc.n)
				if v < tc.m || v >= tc.n {
					t.Fatalf("UniformIntRange(%d, %d) = %d, out of range", tc.m, tc.n, v)
				}
			}
		})
	}

	for _, bad := range [][2]int{{0, 0}, {5, 5}, {5, 4}, {1, -1}} {
		t.Run(fmt.Sprintf("panic_%d_%d", bad[0], bad[1]), func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("UniformIntRange(%d, %d) did not panic", bad[0], bad[1])
				}
			}()
			UniformIntRange(bad[0], bad[1])
		})
	}
}

func TestUniformIntRange64(t *testing.T) {
	cases := []struct {
		name string
		m, n int64
	}{
		{"single", 42, 43},
		{"cross_zero", -100, 100},
		{"full_span", math.MinInt64, math.MaxInt64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 500; i++ {
				v := UniformIntRange64(tc.m, tc.n)
				if v < tc.m || v >= tc.n {
					t.Fatalf("UniformIntRange64(%d, %d) = %d, out of range", tc.m, tc.n, v)
				}
			}
		})
	}

	for _, bad := range [][2]int64{{0, 0}, {10, 9}} {
		t.Run(fmt.Sprintf("panic_%d_%d", bad[0], bad[1]), func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("UniformIntRange64(%d, %d) did not panic", bad[0], bad[1])
				}
			}()
			UniformIntRange64(bad[0], bad[1])
		})
	}
}

func TestUniformDuration(t *testing.T) {
	cases := []struct {
		lo, hi time.Duration
	}{
		{5 * time.Millisecond, 10 * time.Millisecond},
		{15 * time.Second, 45 * time.Second},
		{20 * time.Second, 55 * time.Second},
	}
	for _, tc := range cases {
		for i := 0; i < 500; i++ {
			d := UniformDuration(tc.lo, tc.hi)
			if d < tc.lo || d >= tc.hi {
				t.Fatalf("UniformDuration(%v, %v) = %v, out of range", tc.lo, tc.hi, d)
			}
		}
	}

	for _, bad := range [][2]time.Duration{{time.Second, time.Second}, {2 * time.Second, time.Second}} {
		t.Run(fmt.Sprintf("panic_%v_%v", bad[0], bad[1]), func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("UniformDuration(%v, %v) did not panic", bad[0], bad[1])
				}
			}()
			UniformDuration(bad[0], bad[1])
		})
	}
}

func TestCSPRNGConcurrent(t *testing.T) {
	const goroutines = 8
	const iters = 2000
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			var buf [24]byte
			for i := 0; i < iters; i++ {
				ReadBytes(buf[:])
				_ = Uint32()
				if NonZeroUint32() == 0 {
					t.Error("NonZeroUint32 returned 0")
					return
				}
				_ = Uint64()
				if NonZeroUint64() == 0 {
					t.Error("NonZeroUint64 returned 0")
					return
				}
				if v := UniformIntn(17); v < 0 || v >= 17 {
					t.Errorf("UniformIntn(17) = %d", v)
					return
				}
				if v := UniformIntRange(10, 50); v < 10 || v >= 50 {
					t.Errorf("UniformIntRange(10, 50) = %d", v)
					return
				}
				if v := Intn(100); v < 0 || v >= 100 {
					t.Errorf("Intn(100) = %d", v)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func BenchmarkUint64(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = Uint64()
	}
}

func BenchmarkUniformIntn(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = UniformIntn(1000)
	}
}

func BenchmarkReadBytes16(b *testing.B) {
	var buf [16]byte
	for i := 0; i < b.N; i++ {
		ReadBytes(buf[:])
	}
}

func BenchmarkIntn(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = Intn(256)
	}
}

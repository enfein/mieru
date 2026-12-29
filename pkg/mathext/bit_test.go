// Copyright (C) 2023  mieru authors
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

package mathext

import (
	"math/bits"
	mrand "math/rand"
	"testing"
)

func TestRepeatUint32(t *testing.T) {
	tests := []struct {
		name string
		in   uint32
		want uint64
	}{
		{name: "zero", in: 0, want: 0},
		{name: "pattern", in: 0x12345678, want: 0x1234567812345678},
		{name: "all bits set", in: 0xffffffff, want: 0xffffffffffffffff},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RepeatUint32(tt.in); got != tt.want {
				t.Errorf("RepeatUint32(%#x) = %#x, want %#x", tt.in, got, tt.want)
			}
		})
	}
}

func TestPDEP(t *testing.T) {
	tests := []struct {
		name string
		x    uint64
		mask uint64
		want uint64
	}{
		{name: "zero mask", x: ^uint64(0), mask: 0, want: 0},
		{name: "zero value", x: 0, mask: ^uint64(0), want: 0},
		{name: "all bits", x: ^uint64(0), mask: ^uint64(0), want: ^uint64(0)},
		{name: "alternating mask", x: 0xb, mask: 0x55, want: 0x45},
		{name: "sparse mask", x: 0xd, mask: 0x32, want: 0x22},
		{name: "highest bit", x: 1, mask: 1 << 63, want: 1 << 63},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := PDEP(test.x, test.mask); got != test.want {
				t.Fatalf("PDEP(%#x, %#x) = %#x, want %#x", test.x, test.mask, got, test.want)
			}
			if got := pdepGeneric(test.x, test.mask); got != test.want {
				t.Fatalf("pdepGeneric(%#x, %#x) = %#x, want %#x", test.x, test.mask, got, test.want)
			}
		})
	}
}

func TestPEXT(t *testing.T) {
	tests := []struct {
		name string
		x    uint64
		mask uint64
		want uint64
	}{
		{name: "zero mask", x: ^uint64(0), mask: 0, want: 0},
		{name: "zero value", x: 0, mask: ^uint64(0), want: 0},
		{name: "all bits", x: ^uint64(0), mask: ^uint64(0), want: ^uint64(0)},
		{name: "alternating mask", x: 0x45, mask: 0x55, want: 0xb},
		{name: "sparse mask", x: 0x22, mask: 0x32, want: 0x5},
		{name: "highest bit", x: 1 << 63, mask: 1 << 63, want: 1},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := PEXT(test.x, test.mask); got != test.want {
				t.Fatalf("PEXT(%#x, %#x) = %#x, want %#x", test.x, test.mask, got, test.want)
			}
			if got := pextGeneric(test.x, test.mask); got != test.want {
				t.Fatalf("pextGeneric(%#x, %#x) = %#x, want %#x", test.x, test.mask, got, test.want)
			}
		})
	}
}

func TestPDEPAndPEXTGenerated(t *testing.T) {
	r := mrand.New(mrand.NewSource(0))
	for i := 0; i < 10_000; i++ {
		x := r.Uint64()
		mask := r.Uint64()

		if got, want := PDEP(x, mask), pdepReference(x, mask); got != want {
			t.Fatalf("PDEP(%#x, %#x) = %#x, want %#x", x, mask, got, want)
		}
		if got, want := pdepGeneric(x, mask), pdepReference(x, mask); got != want {
			t.Fatalf("pdepGeneric(%#x, %#x) = %#x, want %#x", x, mask, got, want)
		}
		if got, want := PEXT(x, mask), pextReference(x, mask); got != want {
			t.Fatalf("PEXT(%#x, %#x) = %#x, want %#x", x, mask, got, want)
		}
		if got, want := pextGeneric(x, mask), pextReference(x, mask); got != want {
			t.Fatalf("pextGeneric(%#x, %#x) = %#x, want %#x", x, mask, got, want)
		}

		lowMask := ^uint64(0)
		if n := bits.OnesCount64(mask); n < 64 {
			lowMask = 1<<n - 1
		}
		if got, want := PEXT(PDEP(x, mask), mask), x&lowMask; got != want {
			t.Fatalf("PEXT(PDEP(%#x, %#x), %#x) = %#x, want %#x", x, mask, mask, got, want)
		}
		if got, want := PDEP(PEXT(x, mask), mask), x&mask; got != want {
			t.Fatalf("PDEP(PEXT(%#x, %#x), %#x) = %#x, want %#x", x, mask, mask, got, want)
		}
	}
}

func pdepReference(x, mask uint64) uint64 {
	var result uint64
	srcBit := uint64(1)
	for maskBit := uint64(1); maskBit != 0; maskBit <<= 1 {
		if mask&maskBit == 0 {
			continue
		}
		if x&srcBit != 0 {
			result |= maskBit
		}
		srcBit <<= 1
	}
	return result
}

func pextReference(x, mask uint64) uint64 {
	var result uint64
	resultBit := uint64(1)
	for maskBit := uint64(1); maskBit != 0; maskBit <<= 1 {
		if mask&maskBit == 0 {
			continue
		}
		if x&maskBit != 0 {
			result |= resultBit
		}
		resultBit <<= 1
	}
	return result
}

func TestPermuteMask64(t *testing.T) {
	const base = uint64(0x0123456789abcdef)
	tests := []struct {
		name   string
		base   uint64
		ctrl11 uint16
		want   uint64
	}{
		{name: "identity", base: base, ctrl11: 0x000, want: base},
		{name: "swap1", base: base, ctrl11: 0x001, want: 0x02138a9b4657cedf},
		{name: "swap2", base: base, ctrl11: 0x002, want: 0x048c159d26ae37bf},
		{name: "swap4", base: base, ctrl11: 0x004, want: 0x1032547698badcfe},
		{name: "swap8", base: base, ctrl11: 0x008, want: 0x23016745ab89efcd},
		{name: "swap16", base: base, ctrl11: 0x010, want: 0x45670123cdef89ab},
		{name: "rotate left 8", base: base, ctrl11: 8 << 5, want: 0x23456789abcdef01},
		{name: "rotate left 63", base: base, ctrl11: 63 << 5, want: 0x8091a2b3c4d5e6f7},
		{name: "all swaps and rot32 reverses bits", base: base, ctrl11: 0x01f | (32 << 5), want: bits.Reverse64(base)},
		{name: "ignores upper 5 bits", base: base, ctrl11: 0xf800 | 0x001, want: 0x02138a9b4657cedf},
		{name: "zero base", base: 0, ctrl11: 0x7ff, want: 0},
		{name: "all ones base", base: ^uint64(0), ctrl11: 0x7ff, want: ^uint64(0)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := PermuteMask64(tt.base, tt.ctrl11); got != tt.want {
				t.Fatalf("PermuteMask64(%#016x, %#04x) = %#016x, want %#016x", tt.base, tt.ctrl11, got, tt.want)
			}
		})
	}
}

func TestPermuteMask64ExhaustiveCtrl(t *testing.T) {
	bases := []uint64{
		0x0000000000000000,
		0xffffffffffffffff,
		0x0000000000000001,
		0x8000000000000000,
		0x0123456789abcdef,
		0x55555555aaaaaaaa, // weight 32
		0x77777777f0f0f0f0, // weight 40
		0x77777777ffffffff, // weight 56
	}
	r := mrand.New(mrand.NewSource(42))
	for i := 0; i < 16; i++ {
		bases = append(bases, r.Uint64())
	}

	for _, base := range bases {
		wantWeight := bits.OnesCount64(base)
		for ctrl := uint16(0); ctrl < 2048; ctrl++ {
			got := PermuteMask64(base, ctrl)
			want := permuteMask64Reference(base, ctrl)
			if got != want {
				t.Fatalf("PermuteMask64(%#016x, %#04x) = %#016x, want %#016x", base, ctrl, got, want)
			}
			if bits.OnesCount64(got) != wantWeight {
				t.Fatalf("PermuteMask64(%#016x, %#04x) changed weight from %d to %d", base, ctrl, wantWeight, bits.OnesCount64(got))
			}
			if gotUpper := PermuteMask64(base, ctrl|0xf800); gotUpper != got {
				t.Fatalf("PermuteMask64(%#016x, %#04x) = %#016x, want %#016x", base, ctrl|0xf800, gotUpper, got)
			}
			if ctrl < 32 {
				if inv := PermuteMask64(got, ctrl); inv != base {
					t.Fatalf("swap involution failed for base=%#016x ctrl=%#04x: got %#016x", base, ctrl, inv)
				}
			}
		}
	}
}

func permuteMask64Reference(base uint64, ctrl11 uint16) uint64 {
	x := base
	if ctrl11&0x01 != 0 {
		x = ((x & 0x5555555555555555) << 1) | ((x >> 1) & 0x5555555555555555)
	}
	if ctrl11&0x02 != 0 {
		x = ((x & 0x3333333333333333) << 2) | ((x >> 2) & 0x3333333333333333)
	}
	if ctrl11&0x04 != 0 {
		x = ((x & 0x0F0F0F0F0F0F0F0F) << 4) | ((x >> 4) & 0x0F0F0F0F0F0F0F0F)
	}
	if ctrl11&0x08 != 0 {
		x = ((x & 0x00FF00FF00FF00FF) << 8) | ((x >> 8) & 0x00FF00FF00FF00FF)
	}
	if ctrl11&0x10 != 0 {
		x = ((x & 0x0000FFFF0000FFFF) << 16) | ((x >> 16) & 0x0000FFFF0000FFFF)
	}
	rot := int((ctrl11 >> 5) & 63)
	return bits.RotateLeft64(x, rot)
}

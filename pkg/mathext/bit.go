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

import "math/bits"

var (
	pdepImpl = pdepGeneric
	pextImpl = pextGeneric
)

// RepeatUint32 returns a uint64 whose high and low 32 bits are both v.
func RepeatUint32(v uint32) uint64 {
	return uint64(v)<<32 | uint64(v)
}

// PDEP deposits the low bits of x into the bit positions selected by mask.
// Bits in positions not selected by mask are cleared.
func PDEP(x, mask uint64) uint64 {
	return pdepImpl(x, mask)
}

// PEXT extracts the bits of x selected by mask and packs them into the low
// bits of the result. Bits in all other result positions are cleared.
func PEXT(x, mask uint64) uint64 {
	return pextImpl(x, mask)
}

// PermuteMask64 applies a weight-preserving permutation to base controlled by
// the low 11 bits of ctrl11: bits 0..4 conditionally apply the five commuting
// bit-group swap involutions (1, 2, 4, 8, and 16-bit groups) in constant time,
// and bits 5..10 specify a left bit rotation (0..63).
func PermuteMask64(base uint64, ctrl11 uint16) uint64 {
	x := base
	c := uint64(ctrl11)

	s1 := ((x & 0x5555555555555555) << 1) | ((x >> 1) & 0x5555555555555555)
	x ^= (x ^ s1) & -(c & 1)

	s2 := ((x & 0x3333333333333333) << 2) | ((x >> 2) & 0x3333333333333333)
	x ^= (x ^ s2) & -((c >> 1) & 1)

	s4 := ((x & 0x0F0F0F0F0F0F0F0F) << 4) | ((x >> 4) & 0x0F0F0F0F0F0F0F0F)
	x ^= (x ^ s4) & -((c >> 2) & 1)

	s8 := ((x & 0x00FF00FF00FF00FF) << 8) | ((x >> 8) & 0x00FF00FF00FF00FF)
	x ^= (x ^ s8) & -((c >> 3) & 1)

	s16 := ((x & 0x0000FFFF0000FFFF) << 16) | ((x >> 16) & 0x0000FFFF0000FFFF)
	x ^= (x ^ s16) & -((c >> 4) & 1)

	rot := int((ctrl11 >> 5) & 63)
	return bits.RotateLeft64(x, rot)
}

// pdepGeneric computes parallel bit deposit in constant time over 64 fixed
// iterations without secret-dependent branches or variable shift counts.
func pdepGeneric(x, mask uint64) uint64 {
	var result uint64
	maskBit := uint64(1)
	for i := 0; i < 64; i++ {
		m := mask & 1
		sel := -m
		result |= maskBit & -(x & m)
		x ^= (x ^ (x >> 1)) & sel
		mask >>= 1
		maskBit <<= 1
	}
	return result
}

// pextGeneric computes parallel bit extract in constant time over 64 fixed
// iterations without secret-dependent branches or variable shift counts.
func pextGeneric(x, mask uint64) uint64 {
	var result uint64
	resultBit := uint64(1)
	for i := 0; i < 64; i++ {
		m := mask & 1
		sel := -m
		result |= resultBit & -(x & m)
		resultBit ^= (resultBit ^ (resultBit << 1)) & sel
		x >>= 1
		mask >>= 1
	}
	return result
}

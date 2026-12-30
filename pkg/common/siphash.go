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

package common

import (
	"encoding/binary"
	"math/bits"
)

const (
	sipInitV0 uint64 = 0x736f6d6570736575
	sipInitV1 uint64 = 0x646f72616e646f6d
	sipInitV2 uint64 = 0x6c7967656e657261
	sipInitV3 uint64 = 0x7465646279746573
)

// SipHash64 computes the 64-bit SipHash-2-4 keyed hash of data using key (k0, k1).
func SipHash64(k0, k1 uint64, data []byte) uint64 {
	v0 := sipInitV0 ^ k0
	v1 := sipInitV1 ^ k1
	v2 := sipInitV2 ^ k0
	v3 := sipInitV3 ^ k1

	v0, v1, v2, v3 = sipHashCompress(v0, v1, v2, v3, data)

	v2 ^= 0xff
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	return v0 ^ v1 ^ v2 ^ v3
}

// SipHash128 computes the 128-bit SipHash-2-4 keyed hash of data using key (k0, k1).
// The returned words correspond to the little-endian low and high 64-bit halves
// of the standard 16-byte SipHash-2-4-128 output.
func SipHash128(k0, k1 uint64, data []byte) [2]uint64 {
	v0 := sipInitV0 ^ k0
	v1 := sipInitV1 ^ k1 ^ 0xee
	v2 := sipInitV2 ^ k0
	v3 := sipInitV3 ^ k1

	v0, v1, v2, v3 = sipHashCompress(v0, v1, v2, v3, data)

	v2 ^= 0xee
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	h0 := v0 ^ v1 ^ v2 ^ v3

	v1 ^= 0xdd
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	h1 := v0 ^ v1 ^ v2 ^ v3

	return [2]uint64{h0, h1}
}

func sipHashCompress(v0, v1, v2, v3 uint64, data []byte) (uint64, uint64, uint64, uint64) {
	b := uint64(len(data)) << 56
	for len(data) >= 8 {
		m := binary.LittleEndian.Uint64(data[:8])
		v3 ^= m
		v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
		v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
		v0 ^= m
		data = data[8:]
	}

	switch len(data) {
	case 7:
		b |= uint64(data[6]) << 48
		fallthrough
	case 6:
		b |= uint64(data[5]) << 40
		fallthrough
	case 5:
		b |= uint64(data[4]) << 32
		fallthrough
	case 4:
		b |= uint64(data[3]) << 24
		fallthrough
	case 3:
		b |= uint64(data[2]) << 16
		fallthrough
	case 2:
		b |= uint64(data[1]) << 8
		fallthrough
	case 1:
		b |= uint64(data[0])
	}

	v3 ^= b
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0 ^= b
	return v0, v1, v2, v3
}

func sipRound(v0, v1, v2, v3 uint64) (uint64, uint64, uint64, uint64) {
	v0 += v1
	v1 = bits.RotateLeft64(v1, 13)
	v1 ^= v0
	v0 = bits.RotateLeft64(v0, 32)
	v2 += v3
	v3 = bits.RotateLeft64(v3, 16)
	v3 ^= v2
	v0 += v3
	v3 = bits.RotateLeft64(v3, 21)
	v3 ^= v0
	v2 += v1
	v1 = bits.RotateLeft64(v1, 17)
	v1 ^= v2
	v2 = bits.RotateLeft64(v2, 32)
	return v0, v1, v2, v3
}

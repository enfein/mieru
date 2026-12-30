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
	"testing"
)

func TestSipHashReferenceVectors(t *testing.T) {
	key := [16]byte{
		0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
		0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
	}
	k0 := binary.LittleEndian.Uint64(key[0:8])
	k1 := binary.LittleEndian.Uint64(key[8:16])

	// Reference vectors verified against the Aumasson-Bernstein SipHash-2-4
	// specification (64-bit and 128-bit variants) and OpenSSL EVP_MAC SIPHASH.
	tests := []struct {
		msgLen  int
		want64  uint64
		want128 [2]uint64
	}{
		{msgLen: 0, want64: 0x726fdb47dd0e0e31, want128: [2]uint64{0xe6a825ba047f81a3, 0x930255c71472f66d}},
		{msgLen: 1, want64: 0x74f839c593dc67fd, want128: [2]uint64{0x44af996bd8c187da, 0x45fc229b11597634}},
		{msgLen: 2, want64: 0x0d6c8009d9a94f5a, want128: [2]uint64{0xc75da4a48d227781, 0xe4ff0af6de8ba3fc}},
		{msgLen: 3, want64: 0x85676696d7fb7e2d, want128: [2]uint64{0x4ea967520cb6709c, 0x51ed8529b0b6335f}},
		{msgLen: 4, want64: 0xcf2794e0277187b7, want128: [2]uint64{0xaf8f9c2dc16481f8, 0x7955cd7b7c6e0f7d}},
		{msgLen: 5, want64: 0x18765564cd99a68d, want128: [2]uint64{0x886f778059876813, 0x27960e69077a5254}},
		{msgLen: 6, want64: 0xcbc9466e58fee3ce, want128: [2]uint64{0x1386208b33caee14, 0x5ea1d78f30a05e48}},
		{msgLen: 7, want64: 0xab0200f58b01d137, want128: [2]uint64{0x53c1dbd8beebf1a1, 0x3982f01fa64ab8c0}},
		{msgLen: 8, want64: 0x93f5f5799a932462, want128: [2]uint64{0x61f55862baa9623b, 0xb49714f364e2830f}},
		{msgLen: 9, want64: 0x9e0082df0ba9e4b0, want128: [2]uint64{0xabbad90a06994426, 0xed716dbb028b7fc4}},
		{msgLen: 14, want64: 0xf723ca908e7af2ee, want128: [2]uint64{0x9cded766aceffc31, 0x024949e45f48c77e}},
		{msgLen: 15, want64: 0xa129ca6149be45e5, want128: [2]uint64{0x11a8b03399e99354, 0xd9c3cf970fec087e}},
		{msgLen: 16, want64: 0x3f2acc7f57c29bdb, want128: [2]uint64{0xbb54b067caa4e26e, 0x77052385bf1533fd}},
		{msgLen: 31, want64: 0x32d892fad841c342, want128: [2]uint64{0xfcfa233218b03929, 0x353dc4524fde2317}},
		{msgLen: 32, want64: 0x7127512f72f27cce, want128: [2]uint64{0x3efcea5eca56397c, 0x68eb4665559d3e36}},
		{msgLen: 63, want64: 0x958a324ceb064572, want128: [2]uint64{0x4a83502f77d15051, 0x7cbd3f979a063e50}},
		{msgLen: 255, want64: 0xa9c169fec74db21a, want128: [2]uint64{0x8e5f162875b69b1c, 0xab0e9b79e3488246}},
		{msgLen: 256, want64: 0x999d0526d2a7bfd7, want128: [2]uint64{0x464c83d30403a067, 0xcb9a575f7beeea12}},
		{msgLen: 257, want64: 0x8a817b8d55b29748, want128: [2]uint64{0x23bb6fefe1fe251b, 0xfc95296c05269c17}},
	}

	for _, tc := range tests {
		msg := make([]byte, tc.msgLen)
		for i := range msg {
			msg[i] = byte(i)
		}
		if got64 := SipHash64(k0, k1, msg); got64 != tc.want64 {
			t.Errorf("SipHash64(len=%d) = 0x%016x, want 0x%016x", tc.msgLen, got64, tc.want64)
		}
		if got128 := SipHash128(k0, k1, msg); got128 != tc.want128 {
			t.Errorf("SipHash128(len=%d) = [0x%016x, 0x%016x], want [0x%016x, 0x%016x]",
				tc.msgLen, got128[0], got128[1], tc.want128[0], tc.want128[1])
		}
	}
}

func TestSipHashSensitivity(t *testing.T) {
	msg := []byte("mv4-udp-hsid-sample-input-payload-for-siphash")
	const (
		k0 uint64 = 0x0123456789abcdef
		k1 uint64 = 0xfedcba9876543210
	)

	base64 := SipHash64(k0, k1, msg)
	base128 := SipHash128(k0, k1, msg)

	if got := SipHash64(k0^1, k1, msg); got == base64 {
		t.Error("SipHash64 did not change when k0 changed")
	}
	if got := SipHash64(k0, k1^1, msg); got == base64 {
		t.Error("SipHash64 did not change when k1 changed")
	}
	if got := SipHash128(k0^1, k1, msg); got == base128 {
		t.Error("SipHash128 did not change when k0 changed")
	}
	if got := SipHash128(k0, k1^1, msg); got == base128 {
		t.Error("SipHash128 did not change when k1 changed")
	}

	flipped := append([]byte(nil), msg...)
	flipped[len(flipped)-1] ^= 0x80
	if got := SipHash64(k0, k1, flipped); got == base64 {
		t.Error("SipHash64 did not change when message changed")
	}
	if got := SipHash128(k0, k1, flipped); got == base128 {
		t.Error("SipHash128 did not change when message changed")
	}
}

func TestSipHashZeroAllocs(t *testing.T) {
	var data [41]byte
	const (
		k0 uint64 = 0x0706050403020100
		k1 uint64 = 0x0f0e0d0c0b0a0908
	)
	if allocs := testing.AllocsPerRun(100, func() {
		_ = SipHash64(k0, k1, data[:])
	}); allocs != 0 {
		t.Errorf("SipHash64 allocs = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = SipHash128(k0, k1, data[:])
	}); allocs != 0 {
		t.Errorf("SipHash128 allocs = %v, want 0", allocs)
	}
}

var (
	benchSipHash64Sink  uint64
	benchSipHash128Sink [2]uint64
)

func BenchmarkSipHash64(b *testing.B) {
	var data [56]byte
	const (
		k0 uint64 = 0x0706050403020100
		k1 uint64 = 0x0f0e0d0c0b0a0908
	)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchSipHash64Sink = SipHash64(k0, k1, data[:])
	}
}

func BenchmarkSipHash128(b *testing.B) {
	var data [41]byte
	const (
		k0 uint64 = 0x0706050403020100
		k1 uint64 = 0x0f0e0d0c0b0a0908
	)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchSipHash128Sink = SipHash128(k0, k1, data[:])
	}
}

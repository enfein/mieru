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
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/bits"
	"testing"

	"github.com/enfein/mieru/v3/pkg/rng"
	"golang.org/x/crypto/chacha20"
)

func mustDecodeHex32(t *testing.T, s string) [32]byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		t.Fatalf("invalid 32-byte hex %q: err=%v len=%d", s, err, len(b))
	}
	var out [32]byte
	copy(out[:], b)
	return out
}

func mustDecodeHex16(t *testing.T, s string) [16]byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 16 {
		t.Fatalf("invalid 16-byte hex %q: err=%v len=%d", s, err, len(b))
	}
	var out [16]byte
	copy(out[:], b)
	return out
}

func TestWireModeHelpersV4(t *testing.T) {
	tests := []struct {
		mode      uint8
		valid     bool
		chunkSize int
	}{
		{WireModeOff, true, 0},
		{WireMode32, true, 4},
		{WireMode40, true, 5},
		{WireMode48, true, 6},
		{4, false, 0},
		{WireModeASCII, true, 0},
		{6, false, 0},
		{255, false, 0},
	}
	for _, tc := range tests {
		if got := IsValidWireModeV4(tc.mode); got != tc.valid {
			t.Errorf("IsValidWireModeV4(%d) = %v, want %v", tc.mode, got, tc.valid)
		}
		if got := WireModeChunkBytesV4(tc.mode); got != tc.chunkSize {
			t.Errorf("WireModeChunkBytesV4(%d) = %d, want %d", tc.mode, got, tc.chunkSize)
		}
	}
}

func TestBase64StdHelpers(t *testing.T) {
	if len(Base64StdAlphabet) != 64 {
		t.Fatalf("len(Base64StdAlphabet) = %d, want 64", len(Base64StdAlphabet))
	}
	seen := make(map[byte]bool, 64)
	for i := 0; i < len(Base64StdAlphabet); i++ {
		ch := Base64StdAlphabet[i]
		seen[ch] = true
		if !IsBase64StdByte(ch) {
			t.Fatalf("IsBase64StdByte(%q) = false, want true", ch)
		}
		if got := DecodeBase64StdByte(ch); got != int8(i) {
			t.Fatalf("DecodeBase64StdByte(%q) = %d, want %d", ch, got, i)
		}
	}
	for b := 0; b < 256; b++ {
		ch := byte(b)
		if seen[ch] {
			continue
		}
		if IsBase64StdByte(ch) {
			t.Fatalf("IsBase64StdByte(0x%02x) = true, want false", ch)
		}
		if got := DecodeBase64StdByte(ch); got != -1 {
			t.Fatalf("DecodeBase64StdByte(0x%02x) = %d, want -1", ch, got)
		}
	}
	if !IsBase64StdBytes([]byte(Base64StdAlphabet)) {
		t.Fatal("IsBase64StdBytes(Base64StdAlphabet) = false, want true")
	}
	if IsBase64StdBytes([]byte("ABCD=")) {
		t.Fatal("IsBase64StdBytes with '=' returned true, want false")
	}
	if IsBase64StdBytes([]byte("ABCD\r\n")) {
		t.Fatal("IsBase64StdBytes with CRLF returned true, want false")
	}
}

func TestHChaCha20RFCVectorAndCrossCheck(t *testing.T) {
	// draft-irtf-cfrg-xchacha §2.2.1 test vector.
	key := mustDecodeHex32(t, "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	nonce := mustDecodeHex16(t, "000000090000004a0000000031415927")
	want := mustDecodeHex32(t, "82413b4227b27bfed30e42508a877d73a0f9e4d58a74a853c12ec41326d3ecdc")

	got := HChaCha20(key, nonce)
	if got != want {
		t.Fatalf("HChaCha20 RFC vector = %x, want %x", got, want)
	}

	// Cross-check 1,000 random (key, nonce) pairs against golang.org/x/crypto/chacha20.HChaCha20.
	for i := 0; i < 1000; i++ {
		var k [32]byte
		var n [16]byte
		rng.ReadBytes(k[:])
		rng.ReadBytes(n[:])

		got := HChaCha20(k, n)
		refSlice, err := chacha20.HChaCha20(k[:], n[:])
		if err != nil {
			t.Fatalf("chacha20.HChaCha20 failed: %v", err)
		}
		var ref [32]byte
		copy(ref[:], refSlice)
		if got != ref {
			t.Fatalf("iteration %d: HChaCha20 mismatch: got %x, want %x", i, got, ref)
		}
	}
}

func TestX25519RFC7748AndLowOrderRejection(t *testing.T) {
	// RFC 7748 §6.1 Alice/Bob test vector.
	alicePriv := mustDecodeHex32(t, "77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a")
	alicePubWant := mustDecodeHex32(t, "8520f0098930a754748b7ddcb43ef75a0dbf3a0d26381af4eba4a98eaa9b4e6a")
	bobPriv := mustDecodeHex32(t, "5dab087e624a8a4b79e17f8b83800ee66f3bb1292618b6fd1c2f8b27ff88e0eb")
	bobPubWant := mustDecodeHex32(t, "de9edb7d7b7dc1b4d35b61c2ece435373f8343c85b78674dadfc7e146f882b4f")
	sharedWant := mustDecodeHex32(t, "4a5d9d5ba4ce2de1728e3bf480350f25e07e21c947d19e3376f09b3c1e161742")

	alicePub, err := X25519PublicKey(alicePriv)
	if err != nil || alicePub != alicePubWant {
		t.Fatalf("X25519PublicKey(alice) = %x (err=%v), want %x", alicePub, err, alicePubWant)
	}
	bobPub, err := X25519PublicKey(bobPriv)
	if err != nil || bobPub != bobPubWant {
		t.Fatalf("X25519PublicKey(bob) = %x (err=%v), want %x", bobPub, err, bobPubWant)
	}

	s1, err := X25519DH(alicePriv, bobPub)
	if err != nil || s1 != sharedWant {
		t.Fatalf("X25519DH(alice, bobPub) = %x (err=%v), want %x", s1, err, sharedWant)
	}
	s2, err := X25519DH(bobPriv, alicePub)
	if err != nil || s2 != sharedWant {
		t.Fatalf("X25519DH(bob, alicePub) = %x (err=%v), want %x", s2, err, sharedWant)
	}

	// Random keypair agreement.
	privA, pubA, err := GenerateX25519Keypair()
	if err != nil {
		t.Fatalf("GenerateX25519Keypair(A) failed: %v", err)
	}
	privB, pubB, err := GenerateX25519Keypair()
	if err != nil {
		t.Fatalf("GenerateX25519Keypair(B) failed: %v", err)
	}
	dhAB, err := X25519DH(privA, pubB)
	if err != nil {
		t.Fatalf("X25519DH(A, B) failed: %v", err)
	}
	dhBA, err := X25519DH(privB, pubA)
	if err != nil {
		t.Fatalf("X25519DH(B, A) failed: %v", err)
	}
	if dhAB != dhBA {
		t.Fatalf("random X25519DH mismatch: %x != %x", dhAB, dhBA)
	}

	// Low-order Curve25519 points (RFC 7748 / SafeCurves) MUST be rejected.
	lowOrderPoints := []string{
		"0000000000000000000000000000000000000000000000000000000000000000", // 0
		"0100000000000000000000000000000000000000000000000000000000000000", // 1
		"e0eb7a7c3b41b8ae1656e3faf19fc46ada098deb9c32b1fd866205165f49b800", // order 8
		"5f9c95bca3508c24b1d0b1559c83ef5b04445cc4581c8e86d8224eddd09f1157", // order 8
		"ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f", // p - 1
		"edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f", // p
		"eeffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f", // p + 1
	}
	var zero [32]byte
	for _, ptHex := range lowOrderPoints {
		pt := mustDecodeHex32(t, ptHex)
		shared, err := X25519DH(alicePriv, pt)
		if !errors.Is(err, ErrLowOrderX25519Point) {
			t.Fatalf("X25519DH(low-order %s): err = %v, want ErrLowOrderX25519Point", ptHex, err)
		}
		if shared != zero {
			t.Fatalf("X25519DH(low-order %s) returned non-zero shared secret %x", ptHex, shared)
		}
	}
}

// referenceSampleWeightMasks256 is an independent implementation
// to cross-check the buffered production implementation.
func referenceSampleWeightMasks256(key [32]byte, nonce [12]byte, weight int) [256]uint64 {
	stream, err := chacha20.NewUnauthenticatedCipher(key[:], nonce[:])
	if err != nil {
		panic(err)
	}
	var table [256]uint64
	var b [2]byte
	var zero2 [2]byte
	for idx := 0; idx < 256; idx++ {
		var pos [64]uint8
		for k := 0; k < 64; k++ {
			pos[k] = uint8(k)
		}
		for i := 0; i < weight; i++ {
			rem := uint32(64 - i)
			limit := (uint32(65536) / rem) * rem
			var w uint32
			for {
				stream.XORKeyStream(b[:], zero2[:])
				w = uint32(binary.BigEndian.Uint16(b[:]))
				if w < limit {
					break
				}
			}
			j := i + int(w%rem)
			pos[i], pos[j] = pos[j], pos[i]
		}
		var mask uint64
		for i := 0; i < weight; i++ {
			mask |= uint64(1) << pos[i]
		}
		table[idx] = mask
	}
	return table
}

func maskTableSHA256Hex(t [256]uint64) string {
	var buf [256 * 8]byte
	for i, v := range t {
		binary.BigEndian.PutUint64(buf[i*8:(i+1)*8], v)
	}
	sum := sha256.Sum256(buf[:])
	return hex.EncodeToString(sum[:])
}

func TestSampleWeightMasks256(t *testing.T) {
	var key [32]byte
	for i := range key {
		key[i] = byte(i*13 + 7)
	}
	nonce := MaskTableNonceV4()

	// Frozen known-answer digests and boundary entries for weights {32, 40, 48}.
	kat := []struct {
		weight     int
		wantSHA256 string
		wantFirst  uint64
		wantLast   uint64
	}{
		{
			weight:     32,
			wantSHA256: "09ed50337d3bba717fd9a9bca425a3414a78ea3a2a42a5b3a5e1f1000beb6738",
			wantFirst:  0x3946537c15ee22ba,
			wantLast:   0x7f188168f7e037a8,
		},
		{
			weight:     40,
			wantSHA256: "d90f7cd5b40899b2318094a91e96c32756fcc822633b00f3bb74e543642475c3",
			wantFirst:  0x394673fd95ee37be,
			wantLast:   0xbf32e1f74fa9c8ef,
		},
		{
			weight:     48,
			wantSHA256: "34ecdfa5b1b606befa54eea34037f2b356682086c970f5048211fa06b33a3dd4",
			wantFirst:  0x3b5e7ffd9fee37fe,
			wantLast:   0x8fbfc3fdeffff58b,
		},
	}

	for _, tc := range kat {
		got := SampleWeightMasks256(key, nonce, tc.weight)
		want := referenceSampleWeightMasks256(key, nonce, tc.weight)
		if got != want {
			t.Fatalf("SampleWeightMasks256(weight=%d) mismatch against reference", tc.weight)
		}
		if gotDigest := maskTableSHA256Hex(got); gotDigest != tc.wantSHA256 {
			t.Fatalf("SampleWeightMasks256(weight=%d) sha256 = %s, want %s", tc.weight, gotDigest, tc.wantSHA256)
		}
		if got[0] != tc.wantFirst || got[255] != tc.wantLast {
			t.Fatalf("SampleWeightMasks256(weight=%d) endpoints = (%016x, %016x), want (%016x, %016x)",
				tc.weight, got[0], got[255], tc.wantFirst, tc.wantLast)
		}
		seen := make(map[uint64]struct{}, 256)
		for idx, mask := range got {
			if pc := bits.OnesCount64(mask); pc != tc.weight {
				t.Fatalf("weight=%d idx=%d popcount=%d, want %d", tc.weight, idx, pc, tc.weight)
			}
			seen[mask] = struct{}{}
		}
		if len(seen) < 250 {
			t.Fatalf("weight=%d produced unexpectedly low unique mask count %d", tc.weight, len(seen))
		}
	}

	// DeriveArmorMasksV4 matches SampleWeightMasks256 for Modes 1..3 and rejects 0, 4, 5.
	for _, mode := range []uint8{WireMode32, WireMode40, WireMode48} {
		got, err := DeriveArmorMasksV4(key, mode)
		if err != nil {
			t.Fatalf("DeriveArmorMasksV4(mode=%d) failed: %v", mode, err)
		}
		want := SampleWeightMasks256(key, MaskTableNonceV4(), 8*WireModeChunkBytesV4(mode))
		if got != want {
			t.Fatalf("DeriveArmorMasksV4(mode=%d) mismatch", mode)
		}
	}
	for _, badMode := range []uint8{WireModeOff, 4, WireModeASCII, 99} {
		if _, err := DeriveArmorMasksV4(key, badMode); !errors.Is(err, ErrInvalidWireModeV4) {
			t.Fatalf("DeriveArmorMasksV4(mode=%d) err=%v, want ErrInvalidWireModeV4", badMode, err)
		}
	}

	// Invalid weight panics.
	for _, badWeight := range []int{0, 16, 24, 56, 64} {
		func(w int) {
			defer func() {
				if recover() == nil {
					t.Fatalf("SampleWeightMasks256(weight=%d) did not panic", w)
				}
			}()
			SampleWeightMasks256(key, nonce, w)
		}(badWeight)
	}
}

func TestGenModePrefix16(t *testing.T) {
	// Invalid modes rejected.
	for _, badMode := range []uint8{4, 6, 255} {
		if _, err := GenModePrefix16(badMode); !errors.Is(err, ErrInvalidWireModeV4) {
			t.Fatalf("GenModePrefix16(%d) err=%v, want ErrInvalidWireModeV4", badMode, err)
		}
	}

	// Mode 5 (ASCII): every byte must be in Base64StdAlphabet and cover all 64 symbols.
	var counts [64]int
	for i := 0; i < 1000; i++ {
		p, err := GenModePrefix16(WireModeASCII)
		if err != nil {
			t.Fatalf("GenModePrefix16(ASCII) failed: %v", err)
		}
		if !IsBase64StdBytes(p[:]) {
			t.Fatalf("GenModePrefix16(ASCII) produced non-Base64Std bytes: %q", p[:])
		}
		for _, b := range p {
			counts[DecodeBase64StdByte(b)]++
		}
	}
	for sym, cnt := range counts {
		if cnt == 0 {
			t.Fatalf("Base64Std symbol %d (%q) never appeared in 16,000 draws", sym, Base64StdAlphabet[sym])
		}
	}

	// Modes 0, 1, 2, 3: check empirical average popcount per byte matches theory.
	// Mode 0 (OFF): 4.000, Mode 1 (32): 2.500, Mode 2 (40): 2.875, Mode 3 (48): 3.250.
	popTests := []struct {
		mode     uint8
		wantMean float64
	}{
		{WireModeOff, 4.000},
		{WireMode32, 2.500},
		{WireMode40, 2.875},
		{WireMode48, 3.250},
	}
	const samples = 4000
	for _, tc := range popTests {
		var totalOnes int
		for i := 0; i < samples; i++ {
			p, err := GenModePrefix16(tc.mode)
			if err != nil {
				t.Fatalf("GenModePrefix16(%d) failed: %v", tc.mode, err)
			}
			w0 := binary.BigEndian.Uint64(p[0:8])
			w1 := binary.BigEndian.Uint64(p[8:16])
			totalOnes += bits.OnesCount64(w0) + bits.OnesCount64(w1)
		}
		mean := float64(totalOnes) / float64(samples*16)
		diff := mean - tc.wantMean
		if diff < 0 {
			diff = -diff
		}
		if diff > 0.05 {
			t.Fatalf("mode %d mean popcount = %.4f, want %.4f (±0.05)", tc.mode, mean, tc.wantMean)
		}
	}
}

func BenchmarkHChaCha20(b *testing.B) {
	var key [32]byte
	var nonce [16]byte
	rng.ReadBytes(key[:])
	rng.ReadBytes(nonce[:])

	b.ReportAllocs()
	b.ResetTimer()
	var sink [32]byte
	for i := 0; i < b.N; i++ {
		nonce[0] = byte(i)
		sink = HChaCha20(key, nonce)
	}
	_ = sink
}

func BenchmarkGenModePrefix16Mode3(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	var sink [16]byte
	for i := 0; i < b.N; i++ {
		var err error
		sink, err = GenModePrefix16(WireMode48)
		if err != nil {
			b.Fatal(err)
		}
	}
	_ = sink
}

func BenchmarkGenModePrefix16ASCII(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	var sink [16]byte
	for i := 0; i < b.N; i++ {
		var err error
		sink, err = GenModePrefix16(WireModeASCII)
		if err != nil {
			b.Fatal(err)
		}
	}
	_ = sink
}

func BenchmarkSampleWeightMasks256(b *testing.B) {
	var key [32]byte
	rng.ReadBytes(key[:])
	nonce := MaskTableNonceV4()

	b.ReportAllocs()
	b.ResetTimer()
	var sink [256]uint64
	for i := 0; i < b.N; i++ {
		sink = SampleWeightMasks256(key, nonce, 48)
	}
	_ = sink
}

func TestHChaCha20AndSampleWeightMasksZeroAllocs(t *testing.T) {
	var key [32]byte
	var nonce16 [16]byte
	rng.ReadBytes(key[:])
	rng.ReadBytes(nonce16[:])
	nonce12 := MaskTableNonceV4()

	if allocs := testing.AllocsPerRun(100, func() {
		_ = HChaCha20(key, nonce16)
	}); allocs != 0 {
		t.Fatalf("HChaCha20 allocated %.1f allocs/op, want 0", allocs)
	}

	if allocs := testing.AllocsPerRun(5, func() {
		_ = SampleWeightMasks256(key, nonce12, 48)
	}); allocs != 0 {
		t.Fatalf("SampleWeightMasks256 allocated %.1f allocs/op, want 0", allocs)
	}

	for _, mode := range []uint8{WireModeOff, WireMode32, WireMode40, WireMode48, WireModeASCII} {
		mode := mode
		if allocs := testing.AllocsPerRun(100, func() {
			if _, err := GenModePrefix16(mode); err != nil {
				t.Fatalf("GenModePrefix16(%d) failed: %v", mode, err)
			}
		}); allocs != 0 {
			t.Fatalf("GenModePrefix16(mode=%d) allocated %.1f allocs/op, want 0", mode, allocs)
		}
	}
}

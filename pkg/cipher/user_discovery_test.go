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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/bits"
	"testing"
	"unsafe"

	"github.com/enfein/mieru/v3/pkg/mathext"
	"github.com/enfein/mieru/v3/pkg/rng"
)

func referenceHintHMAC(userHintKey [32]byte, transportByte uint8, prefix [16]byte) [32]byte {
	mac := hmac.New(sha256.New, userHintKey[:])
	mac.Write([]byte{transportByte})
	mac.Write(prefix[:])
	var out [32]byte
	mac.Sum(out[:0])
	return out
}

// referenceEncodeClientWireNonce is implemented using stdlib crypto/hmac and explicit
// [8]byte scratch packing to cross-check production code.
func referenceEncodeClientWireNonce(
	userHintKey [32]byte,
	masks *UserNonceMasksV4,
	transportByte, wireMode uint8,
	headPadLen int,
	prefix16 [16]byte,
	extraRand [3]byte,
) [ClientWireNonceSize]byte {
	h := referenceHintHMAC(userHintKey, transportByte, prefix16)
	h0 := binary.BigEndian.Uint64(h[0:8])
	h1 := binary.BigEndian.Uint64(h[8:16])
	h2 := binary.BigEndian.Uint64(h[16:24])
	h3 := binary.BigEndian.Uint64(h[24:32])

	var clientWireNonce [ClientWireNonceSize]byte
	copy(clientWireNonce[0:16], prefix16[:])

	switch wireMode {
	case WireModeOff:
		copy(clientWireNonce[16:19], extraRand[0:3])
		clientWireNonce[19] = byte(headPadLen) ^ byte(h0>>32)
		binary.BigEndian.PutUint32(clientWireNonce[20:24], uint32(h0))
	case WireMode32, WireMode40, WireMode48:
		c := WireModeChunkBytesV4(wireMode)
		mask := mathext.PermuteMask64(masks[uint8(h0>>24)][wireMode-1], uint16((h0>>32)&0x7FF))
		padBits := h1 & h2 & h3
		v := (uint32(byte(headPadLen)^byte(h0>>56)) << 24) | (uint32(h0) & 0x00FFFFFF)
		var raw [6]byte
		binary.BigEndian.PutUint32(raw[0:4], v)
		copy(raw[4:c], extraRand[0:c-4])
		var scratch [8]byte
		copy(scratch[8-c:8], raw[0:c])
		src := binary.BigEndian.Uint64(scratch[:])
		chunk2 := mathext.PDEP(src, mask) | (padBits & ^mask)
		binary.BigEndian.PutUint64(clientWireNonce[16:24], chunk2)
	case WireModeASCII:
		clientWireNonce[16] = Base64StdAlphabet[extraRand[0]&63]
		clientWireNonce[17] = Base64StdAlphabet[extraRand[1]&63]
		v36 := (uint64(headPadLen) << 28) | (h0 & 0x0FFFFFFF)
		w36 := v36 ^ (h1 & 0x0000000FFFFFFFFF)
		for j := 0; j < 6; j++ {
			clientWireNonce[18+j] = Base64StdAlphabet[(w36>>uint(30-6*j))&63]
		}
	default:
		panic("unexpected wireMode")
	}
	return clientWireNonce
}

func TestHintMidstateSizeAndZero(t *testing.T) {
	if sz := unsafe.Sizeof(HintMidstate{}); sz != 64 {
		t.Fatalf("unsafe.Sizeof(HintMidstate{}) = %d, want 64 (one cache line)", sz)
	}

	var key [32]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	m := NewHintMidstate(key)
	var zero HintMidstate
	if m == zero {
		t.Fatal("NewHintMidstate returned all-zero midstate")
	}
	m.Zero()
	if m != zero {
		t.Fatal("HintMidstate.Zero did not clear all words")
	}
	// Nil receiver must not panic.
	var nilMidstate *HintMidstate
	nilMidstate.Zero()
}

func TestHintMidstateMatchesStdlibHMAC(t *testing.T) {
	for i := 0; i < 500; i++ {
		var key [32]byte
		var prefix [16]byte
		rng.ReadBytes(key[:])
		rng.ReadBytes(prefix[:])
		mid := NewHintMidstate(key)

		for _, tr := range []uint8{TransportTCPV4, TransportUDPV4} {
			got := mid.SumHint(tr, prefix)
			want := referenceHintHMAC(key, tr, prefix)
			if got != want {
				t.Fatalf("iter %d transport 0x%02x: SumHint=%x, want %x", i, tr, got, want)
			}

			// Also cross-check pure-Go hmacHintGeneric directly so both generic and
			// hardware-accelerated paths are verified on every architecture.
			var kwIn [64]uint32
			prepareHintInnerKW(tr, prefix, &kwIn)
			g0, g1, g2, g3 := hmacHintGeneric(&mid, &kwIn)
			var gotGeneric [32]byte
			binary.BigEndian.PutUint64(gotGeneric[0:8], g0)
			binary.BigEndian.PutUint64(gotGeneric[8:16], g1)
			binary.BigEndian.PutUint64(gotGeneric[16:24], g2)
			binary.BigEndian.PutUint64(gotGeneric[24:32], g3)
			if gotGeneric != want {
				t.Fatalf("iter %d transport 0x%02x: hmacHintGeneric=%x, want %x", i, tr, gotGeneric, want)
			}
		}
	}
}

func TestEncodeClientWireNonceDeterministicKATAndReference(t *testing.T) {
	masterKey := mustDecodeHex32(t, "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	staticKeys := DeriveUserStaticKeysV4(masterKey)
	midstate := NewHintMidstate(staticKeys.UserHintKey)

	prefixBin := mustDecodeHex16(t, "112233445566778899aabbccddeeff00")
	var prefixASCII [16]byte
	copy(prefixASCII[:], "AbCdEfGhIjKlMnOp")
	extraRand := [3]byte{0x2a, 0x3b, 0x4c}

	tests := []struct {
		name       string
		transport  uint8
		mode       uint8
		headPadLen int
		prefix     [16]byte
		wantHex    string
	}{
		{
			name:       "TCP_Mode0_headPad_0",
			transport:  TransportTCPV4,
			mode:       WireModeOff,
			headPadLen: 0,
			prefix:     prefixBin,
			wantHex:    "112233445566778899aabbccddeeff002a3b4c553b41ac5f",
		},
		{
			name:       "TCP_Mode0_headPad_255",
			transport:  TransportTCPV4,
			mode:       WireModeOff,
			headPadLen: 255,
			prefix:     prefixBin,
			wantHex:    "112233445566778899aabbccddeeff002a3b4caa3b41ac5f",
		},
		{
			name:       "UDP_Mode0_headPad_63",
			transport:  TransportUDPV4,
			mode:       WireModeOff,
			headPadLen: 63,
			prefix:     prefixBin,
			wantHex:    "112233445566778899aabbccddeeff002a3b4c33bbac58d2",
		},
		{
			name:       "TCP_Mode1_headPad_199",
			transport:  TransportTCPV4,
			mode:       WireMode32,
			headPadLen: 199,
			prefix:     prefixBin,
			wantHex:    "112233445566778899aabbccddeeff00a9c09d01055810d9",
		},
		{
			name:       "UDP_Mode1_headPad_42",
			transport:  TransportUDPV4,
			mode:       WireMode32,
			headPadLen: 42,
			prefix:     prefixBin,
			wantHex:    "112233445566778899aabbccddeeff000100270c2a01c802",
		},
		{
			name:       "TCP_Mode2_headPad_128",
			transport:  TransportTCPV4,
			mode:       WireMode40,
			headPadLen: 128,
			prefix:     prefixBin,
			wantHex:    "112233445566778899aabbccddeeff0095b01ac123dc3220",
		},
		{
			name:       "UDP_Mode2_headPad_63",
			transport:  TransportUDPV4,
			mode:       WireMode40,
			headPadLen: 63,
			prefix:     prefixBin,
			wantHex:    "112233445566778899aabbccddeeff00001cd5820c34a054",
		},
		{
			name:       "TCP_Mode3_headPad_255",
			transport:  TransportTCPV4,
			mode:       WireMode48,
			headPadLen: 255,
			prefix:     prefixBin,
			wantHex:    "112233445566778899aabbccddeeff00d4403d4a05f29073",
		},
		{
			name:       "UDP_Mode3_headPad_0",
			transport:  TransportUDPV4,
			mode:       WireMode48,
			headPadLen: 0,
			prefix:     prefixBin,
			wantHex:    "112233445566778899aabbccddeeff0008aa86c3090850cb",
		},
		{
			name:       "TCP_Mode5_headPad_255",
			transport:  TransportTCPV4,
			mode:       WireModeASCII,
			headPadLen: 255,
			prefix:     prefixASCII,
			wantHex:    "4162436445664768496a4b6c4d6e4f7071376a37514f4139",
		},
		{
			name:       "UDP_Mode5_headPad_63",
			transport:  TransportUDPV4,
			mode:       WireModeASCII,
			headPadLen: 63,
			prefix:     prefixASCII,
			wantHex:    "4162436445664768496a4b6c4d6e4f7071376a71796b566e",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := encodeClientWireNonceWithPrefix(
				staticKeys.UserHintKey,
				&staticKeys.UserNonceMasks,
				tc.transport,
				tc.mode,
				tc.headPadLen,
				tc.prefix,
				extraRand,
			)
			want := referenceEncodeClientWireNonce(
				staticKeys.UserHintKey,
				&staticKeys.UserNonceMasks,
				tc.transport,
				tc.mode,
				tc.headPadLen,
				tc.prefix,
				extraRand,
			)
			if got != want {
				t.Fatalf("clientWireNonce mismatch:\n got:  %x\n want: %x", got, want)
			}
			gotHex := hex.EncodeToString(got[:])
			if gotHex != tc.wantHex {
				t.Fatalf("clientWireNonce KAT hex = %s, want %s", gotHex, tc.wantHex)
			}
			if tc.mode == WireModeASCII && !IsBase64StdBytes(got[:]) {
				t.Fatalf("Mode 5 clientWireNonce contains non-Base64Std bytes: %q", got[:])
			}

			var probe ClientWireNonceProbe
			if tc.transport == TransportTCPV4 {
				probe = ClassifyClientWireNonceTCP(got)
			} else {
				pkt := make([]byte, 200)
				copy(pkt[:ClientWireNonceSize], got[:])
				if tc.mode == WireModeASCII {
					pkt[len(pkt)-2] = '\r'
					pkt[len(pkt)-1] = '\n'
				}
				probe = ClassifyClientWireNonceUDP(pkt)
			}

			var matches [5]ClientWireNonceMatch
			n := probe.MatchCandidate(&midstate, &staticKeys.UserNonceMasks, &matches)
			if n != 1 {
				t.Fatalf("MatchCandidate returned %d matches (%v), want 1", n, matches[:n])
			}
			if matches[0].WireMode != tc.mode || int(matches[0].HeadPadLen) != tc.headPadLen {
				t.Fatalf("MatchCandidate = {mode:%d headPad:%d}, want {mode:%d headPad:%d}",
					matches[0].WireMode, matches[0].HeadPadLen, tc.mode, tc.headPadLen)
			}
		})
	}
}

func TestEncodeClientWireNonceValidationAndRoundTrip(t *testing.T) {
	masterKey := mustDecodeHex32(t, "a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3b4b5b6b7b8b9babbbcbdbebf")
	staticKeys := DeriveUserStaticKeysV4(masterKey)
	midstate := NewHintMidstate(staticKeys.UserHintKey)

	// Invalid inputs.
	if _, err := EncodeClientWireNonce(staticKeys.UserHintKey, &staticKeys.UserNonceMasks, 0x00, WireModeOff, 0); !errors.Is(err, ErrInvalidTransportV4) {
		t.Fatalf("invalid transport err = %v, want ErrInvalidTransportV4", err)
	}
	if _, err := EncodeClientWireNonce(staticKeys.UserHintKey, &staticKeys.UserNonceMasks, 0x03, WireModeOff, 0); !errors.Is(err, ErrInvalidTransportV4) {
		t.Fatalf("invalid transport 0x03 err = %v, want ErrInvalidTransportV4", err)
	}
	for _, badMode := range []uint8{4, 6, 255} {
		if _, err := EncodeClientWireNonce(staticKeys.UserHintKey, &staticKeys.UserNonceMasks, TransportTCPV4, badMode, 0); !errors.Is(err, ErrInvalidWireModeV4) {
			t.Fatalf("invalid wireMode %d err = %v, want ErrInvalidWireModeV4", badMode, err)
		}
	}
	for _, badPad := range []int{-1, 256, 1000} {
		if _, err := EncodeClientWireNonce(staticKeys.UserHintKey, &staticKeys.UserNonceMasks, TransportTCPV4, WireModeOff, badPad); !errors.Is(err, ErrInvalidHeadPadLen) {
			t.Fatalf("TCP headPadLen=%d err = %v, want ErrInvalidHeadPadLen", badPad, err)
		}
	}
	for _, badPad := range []int{-1, 64, 128, 255} {
		if _, err := EncodeClientWireNonce(staticKeys.UserHintKey, &staticKeys.UserNonceMasks, TransportUDPV4, WireModeOff, badPad); !errors.Is(err, ErrInvalidHeadPadLen) {
			t.Fatalf("UDP headPadLen=%d err = %v, want ErrInvalidHeadPadLen", badPad, err)
		}
	}
	for _, mode := range []uint8{WireMode32, WireMode40, WireMode48} {
		if _, err := EncodeClientWireNonce(staticKeys.UserHintKey, nil, TransportTCPV4, mode, 0); !errors.Is(err, ErrNilUserNonceMasks) {
			t.Fatalf("nil masks mode=%d err = %v, want ErrNilUserNonceMasks", mode, err)
		}
	}
	// Nil masks is valid for Mode 0 and Mode 5.
	for _, mode := range []uint8{WireModeOff, WireModeASCII} {
		if _, err := EncodeClientWireNonce(staticKeys.UserHintKey, nil, TransportTCPV4, mode, 17); err != nil {
			t.Fatalf("EncodeClientWireNonce(nil masks, mode=%d) failed: %v", mode, err)
		}
	}

	// Exhaustive headPadLen round-trip across all 5 valid modes and both transports.
	modes := []uint8{WireModeOff, WireMode32, WireMode40, WireMode48, WireModeASCII}
	for _, mode := range modes {
		for _, headPad := range []int{0, 1, 7, 63, 64, 127, 200, 255} {
			clientWireNonce, err := EncodeClientWireNonce(staticKeys.UserHintKey, &staticKeys.UserNonceMasks, TransportTCPV4, mode, headPad)
			if err != nil {
				t.Fatalf("TCP mode=%d headPad=%d EncodeClientWireNonce failed: %v", mode, headPad, err)
			}
			probe := ClassifyClientWireNonceTCP(clientWireNonce)
			var matches [5]ClientWireNonceMatch
			n := probe.MatchCandidate(&midstate, &staticKeys.UserNonceMasks, &matches)
			found := false
			for i := 0; i < n; i++ {
				if matches[i].WireMode == mode && int(matches[i].HeadPadLen) == headPad {
					found = true
				}
			}
			if !found {
				t.Fatalf("TCP mode=%d headPad=%d not matched (matches=%v)", mode, headPad, matches[:n])
			}

			// Cross-transport MUST NOT match UDP.
			udpPkt := make([]byte, 200)
			copy(udpPkt[:ClientWireNonceSize], clientWireNonce[:])
			udpPkt[len(udpPkt)-2] = '\r'
			udpPkt[len(udpPkt)-1] = '\n'
			udpProbe := ClassifyClientWireNonceUDP(udpPkt)
			if nUDP := udpProbe.MatchCandidate(&midstate, &staticKeys.UserNonceMasks, &matches); nUDP != 0 {
				t.Fatalf("TCP clientWireNonce unexpectedly matched UDP probe: %v", matches[:nUDP])
			}
		}

		for headPad := 0; headPad <= MaxHeadPadLenUDP; headPad++ {
			clientWireNonce, err := EncodeClientWireNonce(staticKeys.UserHintKey, &staticKeys.UserNonceMasks, TransportUDPV4, mode, headPad)
			if err != nil {
				t.Fatalf("UDP mode=%d headPad=%d EncodeClientWireNonce failed: %v", mode, headPad, err)
			}
			pkt := make([]byte, 200)
			copy(pkt[:ClientWireNonceSize], clientWireNonce[:])
			if mode == WireModeASCII {
				pkt[len(pkt)-2] = '\r'
				pkt[len(pkt)-1] = '\n'
			}
			probe := ClassifyClientWireNonceUDP(pkt)
			var matches [5]ClientWireNonceMatch
			n := probe.MatchCandidate(&midstate, &staticKeys.UserNonceMasks, &matches)
			found := false
			for i := 0; i < n; i++ {
				if matches[i].WireMode == mode && int(matches[i].HeadPadLen) == headPad {
					found = true
				}
			}
			if !found {
				t.Fatalf("UDP mode=%d headPad=%d not matched (matches=%v)", mode, headPad, matches[:n])
			}

			// Cross-transport MUST NOT match TCP.
			tcpProbe := ClassifyClientWireNonceTCP(clientWireNonce)
			if nTCP := tcpProbe.MatchCandidate(&midstate, &staticKeys.UserNonceMasks, &matches); nTCP != 0 {
				t.Fatalf("UDP clientWireNonce unexpectedly matched TCP probe: %v", matches[:nTCP])
			}
		}
	}
}

func TestClassifyClientWireNonceMinimumLengthsAndFlags(t *testing.T) {
	var b64ClientWireNonce [ClientWireNonceSize]byte
	copy(b64ClientWireNonce[:], "ABCDEFGHIJKLMNOPQRSTUVWX")
	var binClientWireNonce [ClientWireNonceSize]byte
	for i := range binClientWireNonce {
		binClientWireNonce[i] = byte(0x80 + i)
	}

	// Verify exact Pop24 calculation.
	pBin := ClassifyClientWireNonceTCP(binClientWireNonce)
	wantPop := 0
	for _, b := range binClientWireNonce {
		wantPop += bits.OnesCount8(b)
	}
	if int(pBin.Pop24) != wantPop {
		t.Fatalf("Pop24 = %d, want %d", pBin.Pop24, wantPop)
	}
	if pBin.IsBase64 {
		t.Fatal("binary clientWireNonce reported IsBase64=true")
	}
	if pBin.CanMode[WireModeASCII] || pBin.CanMode[4] {
		t.Fatalf("unexpected CanMode for binary TCP clientWireNonce: %v", pBin.CanMode)
	}
	if !pBin.CanMode[WireModeOff] || !pBin.CanMode[WireMode32] || !pBin.CanMode[WireMode40] || !pBin.CanMode[WireMode48] {
		t.Fatalf("expected Modes 0..3 feasible for streaming TCP: %v", pBin.CanMode)
	}

	// Table-driven wireLen thresholds for TCP and UDP.
	tests := []struct {
		name            string
		transport       uint8
		clientWireNonce [ClientWireNonceSize]byte
		wireLen         int
		endsWithCRLF    bool
		wantCan         [6]bool
	}{
		{
			name:            "UDP_too_short_103",
			transport:       TransportUDPV4,
			clientWireNonce: b64ClientWireNonce,
			wireLen:         103,
			endsWithCRLF:    true,
			wantCan:         [6]bool{false, false, false, false, false, false},
		},
		{
			name:            "UDP_104_mode0_only",
			transport:       TransportUDPV4,
			clientWireNonce: b64ClientWireNonce,
			wireLen:         104,
			endsWithCRLF:    true,
			wantCan:         [6]bool{true, false, false, false, false, false},
		},
		{
			name:            "TCP_132_no_ASCII",
			transport:       TransportTCPV4,
			clientWireNonce: b64ClientWireNonce,
			wireLen:         132,
			endsWithCRLF:    false,
			wantCan:         [6]bool{true, false, false, false, false, false},
		},
		{
			name:            "TCP_133_ASCII_enabled",
			transport:       TransportTCPV4,
			clientWireNonce: b64ClientWireNonce,
			wireLen:         133,
			endsWithCRLF:    false,
			wantCan:         [6]bool{true, false, false, false, false, true},
		},
		{
			name:            "UDP_134_no_ASCII",
			transport:       TransportUDPV4,
			clientWireNonce: b64ClientWireNonce,
			wireLen:         134,
			endsWithCRLF:    true,
			wantCan:         [6]bool{true, false, false, false, false, false},
		},
		{
			name:            "UDP_135_ASCII_with_CRLF",
			transport:       TransportUDPV4,
			clientWireNonce: b64ClientWireNonce,
			wireLen:         135,
			endsWithCRLF:    true,
			wantCan:         [6]bool{true, false, false, false, false, true},
		},
		{
			name:            "UDP_135_ASCII_without_CRLF",
			transport:       TransportUDPV4,
			clientWireNonce: b64ClientWireNonce,
			wireLen:         135,
			endsWithCRLF:    false,
			wantCan:         [6]bool{true, false, false, false, false, false},
		},
		{
			name:            "UDP_136_mode3_enabled",
			transport:       TransportUDPV4,
			clientWireNonce: b64ClientWireNonce,
			wireLen:         136,
			endsWithCRLF:    true,
			wantCan:         [6]bool{true, false, false, true, false, true},
		},
		{
			name:            "UDP_152_mode2_enabled",
			transport:       TransportUDPV4,
			clientWireNonce: b64ClientWireNonce,
			wireLen:         152,
			endsWithCRLF:    true,
			wantCan:         [6]bool{true, false, true, true, false, true},
		},
		{
			name:            "UDP_184_all_modes_enabled",
			transport:       TransportUDPV4,
			clientWireNonce: b64ClientWireNonce,
			wireLen:         184,
			endsWithCRLF:    true,
			wantCan:         [6]bool{true, true, true, true, false, true},
		},
		{
			name:            "UDP_184_binary_no_ASCII",
			transport:       TransportUDPV4,
			clientWireNonce: binClientWireNonce,
			wireLen:         184,
			endsWithCRLF:    true,
			wantCan:         [6]bool{true, true, true, true, false, false},
		},
		{
			name:            "invalid_transport",
			transport:       0x99,
			clientWireNonce: b64ClientWireNonce,
			wireLen:         200,
			endsWithCRLF:    true,
			wantCan:         [6]bool{false, false, false, false, false, false},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := ClassifyClientWireNonce(tc.transport, tc.clientWireNonce, tc.wireLen, tc.endsWithCRLF)
			if p.CanMode != tc.wantCan {
				t.Fatalf("CanMode = %v, want %v", p.CanMode, tc.wantCan)
			}
		})
	}

	// Short UDP packets (< 24 bytes and < 104 bytes) return infeasible probe.
	for _, n := range []int{0, 10, 23, 24, 56, 103} {
		p := ClassifyClientWireNonceUDP(make([]byte, n))
		if p.AnyFeasible() {
			t.Fatalf("ClassifyClientWireNonceUDP(len=%d) reported AnyFeasible=true", n)
		}
	}
}

func TestUDPHeadPadOver63Rejected(t *testing.T) {
	masterKey := mustDecodeHex32(t, "101112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f")
	staticKeys := DeriveUserStaticKeysV4(masterKey)
	midstate := NewHintMidstate(staticKeys.UserHintKey)

	prefixBin := mustDecodeHex16(t, "0102030405060708090a0b0c0d0e0f10")
	var prefixASCII [16]byte
	copy(prefixASCII[:], "0123456789abcdef")
	extraRand := [3]byte{0x11, 0x22, 0x33}

	for _, mode := range []uint8{WireModeOff, WireMode32, WireMode40, WireMode48, WireModeASCII} {
		prefix := prefixBin
		if mode == WireModeASCII {
			prefix = prefixASCII
		}
		for _, badHeadPad := range []int{64, 100, 255} {
			// Build a forged UDP clientWireNonce carrying headPadLen > 63 using the reference encoder.
			forged := referenceEncodeClientWireNonce(
				staticKeys.UserHintKey,
				&staticKeys.UserNonceMasks,
				TransportUDPV4,
				mode,
				badHeadPad,
				prefix,
				extraRand,
			)
			pkt := make([]byte, 200)
			copy(pkt[:ClientWireNonceSize], forged[:])
			if mode == WireModeASCII {
				pkt[len(pkt)-2] = '\r'
				pkt[len(pkt)-1] = '\n'
			}
			probe := ClassifyClientWireNonceUDP(pkt)
			var matches [5]ClientWireNonceMatch
			if n := probe.MatchCandidate(&midstate, &staticKeys.UserNonceMasks, &matches); n != 0 {
				t.Fatalf("UDP mode=%d forged headPad=%d unexpectedly matched: %v", mode, badHeadPad, matches[:n])
			}
		}
	}
}

func TestClientWireNonceBitFlipAndMultiUserIsolation(t *testing.T) {
	const numUsers = 64
	midstates := make([]HintMidstate, numUsers)
	masks := make([]UserNonceMasksV4, numUsers)
	keys := make([]UserStaticKeysV4, numUsers)

	for u := 0; u < numUsers; u++ {
		var mk [32]byte
		binary.BigEndian.PutUint32(mk[0:4], uint32(u+1))
		rng.ReadBytes(mk[4:])
		keys[u] = DeriveUserStaticKeysV4(mk)
		midstates[u] = NewHintMidstate(keys[u].UserHintKey)
		masks[u] = keys[u].UserNonceMasks
	}

	target := 37
	for _, mode := range []uint8{WireModeOff, WireMode32, WireMode40, WireMode48, WireModeASCII} {
		clientWireNonce, err := EncodeClientWireNonce(keys[target].UserHintKey, &masks[target], TransportTCPV4, mode, 123)
		if err != nil {
			t.Fatalf("EncodeClientWireNonce(mode=%d) failed: %v", mode, err)
		}

		// Scan all users: only target user should match.
		probe := ClassifyClientWireNonceTCP(clientWireNonce)
		var matches [5]ClientWireNonceMatch
		matchedUsers := 0
		for u := 0; u < numUsers; u++ {
			n := probe.MatchCandidate(&midstates[u], &masks[u], &matches)
			if u == target {
				if n != 1 || matches[0].WireMode != mode || matches[0].HeadPadLen != 123 {
					t.Fatalf("mode=%d target user %d matches=%v, want mode=%d headPad=123", mode, u, matches[:n], mode)
				}
				matchedUsers++
			} else if n != 0 {
				t.Fatalf("mode=%d non-target user %d unexpectedly matched %v", mode, u, matches[:n])
			}
		}
		if matchedUsers != 1 {
			t.Fatalf("mode=%d matchedUsers=%d, want 1", mode, matchedUsers)
		}

		// Flipping any bit in clientWireNonce[0:16] MUST invalidate the hint for target user.
		for byteIdx := 0; byteIdx < 16; byteIdx++ {
			for bit := uint(0); bit < 8; bit++ {
				tampered := clientWireNonce
				tampered[byteIdx] ^= 1 << bit
				p := ClassifyClientWireNonceTCP(tampered)
				if n := p.MatchCandidate(&midstates[target], &masks[target], &matches); n != 0 {
					t.Fatalf("mode=%d bit flip at byte %d bit %d unexpectedly matched %v", mode, byteIdx, bit, matches[:n])
				}
			}
		}

		// Mode-specific suffix tamper checks.
		switch mode {
		case WireModeOff:
			// Flipping any bit in clientWireNonce[20:24] breaks the 32-bit hint.
			for byteIdx := 20; byteIdx < 24; byteIdx++ {
				tampered := clientWireNonce
				tampered[byteIdx] ^= 0x01
				p := ClassifyClientWireNonceTCP(tampered)
				if n := p.MatchCandidate(&midstates[target], &masks[target], &matches); n != 0 {
					t.Fatalf("Mode 0 suffix flip at byte %d unexpectedly matched", byteIdx)
				}
			}
		case WireMode32, WireMode40, WireMode48:
			// Flipping any ~mask pad bit in chunk2 MUST break Filter 1.
			var pfx [16]byte
			copy(pfx[:], clientWireNonce[0:16])
			h := referenceHintHMAC(keys[target].UserHintKey, TransportTCPV4, pfx)
			h0 := binary.BigEndian.Uint64(h[0:8])
			mask := mathext.PermuteMask64(masks[target][uint8(h0>>24)][mode-1], uint16((h0>>32)&0x7FF))
			chunk2 := binary.BigEndian.Uint64(clientWireNonce[16:24])
			for bit := uint(0); bit < 64; bit++ {
				if (mask & (uint64(1) << bit)) != 0 {
					continue
				}
				tampered := clientWireNonce
				binary.BigEndian.PutUint64(tampered[16:24], chunk2^(uint64(1)<<bit))
				p := ClassifyClientWireNonceTCP(tampered)
				if n := p.MatchCandidate(&midstates[target], &masks[target], &matches); n != 0 {
					t.Fatalf("Mode %d ~mask pad bit %d flip unexpectedly matched %v", mode, bit, matches[:n])
				}
			}
			// Flipping any of the 24 hint bits inside src MUST break the 24-bit hint check.
			shift := uint((mode - 1) * 8)
			for bit := uint(0); bit < 24; bit++ {
				flipMask := mathext.PDEP(uint64(1)<<(bit+shift), mask)
				tampered := clientWireNonce
				binary.BigEndian.PutUint64(tampered[16:24], chunk2^flipMask)
				p := ClassifyClientWireNonceTCP(tampered)
				if n := p.MatchCandidate(&midstates[target], &masks[target], &matches); n != 0 {
					t.Fatalf("Mode %d hint bit %d flip unexpectedly matched %v", mode, bit, matches[:n])
				}
			}
		case WireModeASCII:
			// Replacing any byte in clientWireNonce[18:24] with a non-Base64Std char or different Base64Std char breaks Mode 5.
			for byteIdx := 18; byteIdx < 24; byteIdx++ {
				tampered := clientWireNonce
				tampered[byteIdx] = '='
				p := ClassifyClientWireNonceTCP(tampered)
				if p.CanMode[WireModeASCII] {
					t.Fatalf("Mode 5 non-Base64 byte at %d kept CanMode[5]=true", byteIdx)
				}
				if n := p.MatchCandidate(&midstates[target], &masks[target], &matches); n != 0 {
					t.Fatalf("Mode 5 non-Base64 byte at %d unexpectedly matched", byteIdx)
				}
			}
		}
	}

	// Reflected ServerHello (random 16B serverWireNonce + random bytes) matches 0 users.
	for _, mode := range []uint8{WireModeOff, WireMode32, WireMode40, WireMode48, WireModeASCII} {
		prefix, err := GenModePrefix16(mode)
		if err != nil {
			t.Fatalf("GenModePrefix16(%d) failed: %v", mode, err)
		}
		pkt := make([]byte, 200)
		rng.ReadBytes(pkt)
		copy(pkt[0:16], prefix[:])
		if mode == WireModeASCII {
			for i := 16; i < 24; i++ {
				pkt[i] = Base64StdAlphabet[pkt[i]&63]
			}
			pkt[len(pkt)-2] = '\r'
			pkt[len(pkt)-1] = '\n'
		}
		p := ClassifyClientWireNonceUDP(pkt)
		var matches [5]ClientWireNonceMatch
		for u := 0; u < numUsers; u++ {
			if n := p.MatchCandidate(&midstates[u], &masks[u], &matches); n != 0 {
				t.Fatalf("reflected ServerHello (mode=%d) matched user %d: %v", mode, u, matches[:n])
			}
		}
	}
}

func TestMatchCandidateEdgeCasesAndMultiMatch(t *testing.T) {
	// Nil receivers / arguments must safely return 0 without panicking.
	var probe ClientWireNonceProbe
	var mid HintMidstate
	var masks UserNonceMasksV4
	var out [5]ClientWireNonceMatch
	if n := (*ClientWireNonceProbe)(nil).MatchCandidate(&mid, &masks, &out); n != 0 {
		t.Fatalf("nil probe returned %d", n)
	}
	if n := probe.MatchCandidate(nil, &masks, &out); n != 0 {
		t.Fatalf("nil midstate returned %d", n)
	}
	if n := probe.MatchCandidate(&mid, &masks, nil); n != 0 {
		t.Fatalf("nil out returned %d", n)
	}

	// Verify MatchCandidate returns both Mode 0 and Mode 5 if a probe satisfies both simultaneously.
	masterKey := mustDecodeHex32(t, "feedfacecafebeef0123456789abcdef00112233445566778899aabbccddeeff")
	staticKeys := DeriveUserStaticKeysV4(masterKey)
	mid = NewHintMidstate(staticKeys.UserHintKey)

	var prefix16 [16]byte
	copy(prefix16[:], "ABCDEFGHIJKLMNOP")
	var kwIn [64]uint32
	prepareHintInnerKW(TransportTCPV4, prefix16, &kwIn)
	h0, h1, _, _ := hmacHintFromMidstate(&mid, &kwIn)

	// Construct a synthetic probe where tail32 matches Mode 0 AND w36 matches Mode 5.
	headPadMode0 := uint8(19)
	headPadMode5 := uint8(47)
	v36 := (uint64(headPadMode5) << 28) | (h0 & 0x0FFFFFFF)
	w36 := v36 ^ (h1 & 0x0000000FFFFFFFFF)

	synthetic := ClientWireNonceProbe{
		TransportByte: TransportTCPV4,
		IsBase64:      true,
		CanMode:       [6]bool{true, false, false, false, false, true},
		tail32:        uint32(h0),
		byte19:        headPadMode0 ^ byte(h0>>32),
		w36:           w36,
		kwIn:          kwIn,
	}
	n := synthetic.MatchCandidate(&mid, nil, &out)
	if n != 2 {
		t.Fatalf("synthetic dual-mode probe returned %d matches (%v), want 2", n, out[:n])
	}
	if out[0] != (ClientWireNonceMatch{WireMode: WireModeOff, HeadPadLen: headPadMode0}) ||
		out[1] != (ClientWireNonceMatch{WireMode: WireModeASCII, HeadPadLen: headPadMode5}) {
		t.Fatalf("synthetic dual-mode matches = %v, want [{0 19} {5 47}]", out[:n])
	}
}

func TestDiscoveryZeroAllocs(t *testing.T) {
	masterKey := mustDecodeHex32(t, "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20")
	staticKeys := DeriveUserStaticKeysV4(masterKey)
	midstate := NewHintMidstate(staticKeys.UserHintKey)
	otherMid := NewHintMidstate([32]byte{0xff})

	if allocs := testing.AllocsPerRun(100, func() {
		_ = NewHintMidstate(staticKeys.UserHintKey)
	}); allocs != 0 {
		t.Fatalf("NewHintMidstate allocated %.1f allocs/op, want 0", allocs)
	}

	var prefixBin [16]byte
	var prefixASCII [16]byte
	copy(prefixASCII[:], "ABCDEFGHIJKLMNOP")
	extraRand := [3]byte{1, 2, 3}
	for _, mode := range []uint8{WireModeOff, WireMode32, WireMode40, WireMode48, WireModeASCII} {
		mode := mode
		pfx := prefixBin
		if mode == WireModeASCII {
			pfx = prefixASCII
		}
		if allocs := testing.AllocsPerRun(100, func() {
			_ = encodeClientWireNonceWithPrefix(staticKeys.UserHintKey, &staticKeys.UserNonceMasks, TransportTCPV4, mode, 16, pfx, extraRand)
		}); allocs != 0 {
			t.Fatalf("encodeClientWireNonceWithPrefix(mode=%d) allocated %.1f allocs/op, want 0", mode, allocs)
		}
	}

	clientWireNonce, err := EncodeClientWireNonce(staticKeys.UserHintKey, &staticKeys.UserNonceMasks, TransportUDPV4, WireMode48, 32)
	if err != nil {
		t.Fatalf("EncodeClientWireNonce failed: %v", err)
	}
	pkt := make([]byte, 200)
	copy(pkt[:ClientWireNonceSize], clientWireNonce[:])

	if allocs := testing.AllocsPerRun(100, func() {
		_ = ClassifyClientWireNonceTCP(clientWireNonce)
	}); allocs != 0 {
		t.Fatalf("ClassifyClientWireNonceTCP allocated %.1f allocs/op, want 0", allocs)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		_ = ClassifyClientWireNonceUDP(pkt)
	}); allocs != 0 {
		t.Fatalf("ClassifyClientWireNonceUDP allocated %.1f allocs/op, want 0", allocs)
	}

	probe := ClassifyClientWireNonceUDP(pkt)
	var out [5]ClientWireNonceMatch
	if allocs := testing.AllocsPerRun(100, func() {
		_ = probe.MatchCandidate(&midstate, &staticKeys.UserNonceMasks, &out)
	}); allocs != 0 {
		t.Fatalf("MatchCandidate (hit) allocated %.1f allocs/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = probe.MatchCandidate(&otherMid, &staticKeys.UserNonceMasks, &out)
	}); allocs != 0 {
		t.Fatalf("MatchCandidate (miss) allocated %.1f allocs/op, want 0", allocs)
	}
}

func BenchmarkClassifyClientWireNonceUDP(b *testing.B) {
	pkt := make([]byte, 200)
	rng.ReadBytes(pkt)

	b.ReportAllocs()
	b.ResetTimer()
	var sink ClientWireNonceProbe
	for i := 0; i < b.N; i++ {
		pkt[0] = byte(i)
		sink = ClassifyClientWireNonceUDP(pkt)
	}
	_ = sink
}

func BenchmarkHintMidstateMatchMiss(b *testing.B) {
	var key [32]byte
	rng.ReadBytes(key[:])
	staticKeys := DeriveUserStaticKeysV4(key)
	midstate := NewHintMidstate(staticKeys.UserHintKey)

	pkt := make([]byte, 200)
	rng.ReadBytes(pkt)
	probe := ClassifyClientWireNonceUDP(pkt)
	var out [5]ClientWireNonceMatch

	b.ReportAllocs()
	b.ResetTimer()
	total := 0
	for i := 0; i < b.N; i++ {
		total += probe.MatchCandidate(&midstate, &staticKeys.UserNonceMasks, &out)
	}
	_ = total
}

func BenchmarkHintMidstateMatchMode0Only(b *testing.B) {
	var key [32]byte
	rng.ReadBytes(key[:])
	staticKeys := DeriveUserStaticKeysV4(key)
	midstate := NewHintMidstate(staticKeys.UserHintKey)

	// 104-byte UDP packet: only Mode 0 is feasible.
	pkt := make([]byte, MinClientHelloWireLenOff)
	rng.ReadBytes(pkt)
	probe := ClassifyClientWireNonceUDP(pkt)
	var out [5]ClientWireNonceMatch

	b.ReportAllocs()
	b.ResetTimer()
	total := 0
	for i := 0; i < b.N; i++ {
		total += probe.MatchCandidate(&midstate, &staticKeys.UserNonceMasks, &out)
	}
	_ = total
}

func BenchmarkHintMidstateScan1000Users(b *testing.B) {
	const numUsers = 1000
	midstates := make([]HintMidstate, numUsers)
	masks := make([]UserNonceMasksV4, numUsers)
	for i := 0; i < numUsers; i++ {
		var mk [32]byte
		binary.BigEndian.PutUint32(mk[0:4], uint32(i+1))
		sk := DeriveUserStaticKeysV4(mk)
		midstates[i] = NewHintMidstate(sk.UserHintKey)
		masks[i] = sk.UserNonceMasks
	}

	// Worst-case miss scan of 1,000 users on a 200-byte UDP packet (Modes 0, 1, 2, 3 feasible).
	pkt := make([]byte, 200)
	rng.ReadBytes(pkt)
	probe := ClassifyClientWireNonceUDP(pkt)
	var out [5]ClientWireNonceMatch

	b.ReportAllocs()
	b.ResetTimer()
	total := 0
	for i := 0; i < b.N; i++ {
		for u := 0; u < numUsers; u++ {
			total += probe.MatchCandidate(&midstates[u], &masks[u], &out)
		}
	}
	_ = total
}

func BenchmarkEncodeClientWireNonceMode3(b *testing.B) {
	var mk [32]byte
	rng.ReadBytes(mk[:])
	sk := DeriveUserStaticKeysV4(mk)

	b.ReportAllocs()
	b.ResetTimer()
	var sink [ClientWireNonceSize]byte
	for i := 0; i < b.N; i++ {
		var err error
		sink, err = EncodeClientWireNonce(sk.UserHintKey, &sk.UserNonceMasks, TransportUDPV4, WireMode48, 32)
		if err != nil {
			b.Fatal(err)
		}
	}
	_ = sink
}

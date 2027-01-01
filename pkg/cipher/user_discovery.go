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
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"

	"github.com/enfein/mieru/v3/pkg/mathext"
	"github.com/enfein/mieru/v3/pkg/rng"
)

const (
	// ClientWireNonceSize is the byte length of the ClientHello discovery nonce.
	ClientWireNonceSize = 24

	// MaxHeadPadLenTCP is the maximum ClientHello Block A prefix padding length on TCP (0..255).
	MaxHeadPadLenTCP = 255

	// MaxHeadPadLenUDP is the maximum ClientHello Block A prefix padding length on UDP (0..63).
	MaxHeadPadLenUDP = 63

	// Minimum ClientHello wire packet lengths by wireMode (clientWireNonce + minimum 80B Block A).
	MinClientHelloWireLenOff      = 104 // Mode 0: 24 + 80
	MinClientHelloWireLen48       = 136 // Mode 3 (C=6): 24 + 8*ceil(80/6)
	MinClientHelloWireLen40       = 152 // Mode 2 (C=5): 24 + 8*ceil(80/5)
	MinClientHelloWireLen32       = 184 // Mode 1 (C=4): 24 + 8*ceil(80/4)
	MinClientHelloWireLenASCIITCP = 133 // Mode 5 TCP: 24 + ceil(4*80/3) + 2
	MinClientHelloWireLenASCIIUDP = 135 // Mode 5 UDP: 24 + ceil(4*80/3) + 2 + 2

	sha256Init0 uint32 = 0x6a09e667
	sha256Init1 uint32 = 0xbb67ae85
	sha256Init2 uint32 = 0x3c6ef372
	sha256Init3 uint32 = 0xa54ff53a
	sha256Init4 uint32 = 0x510e527f
	sha256Init5 uint32 = 0x9b05688c
	sha256Init6 uint32 = 0x1f83d9ab
	sha256Init7 uint32 = 0x5be0cd19
)

var (
	// ErrInvalidTransportV4 is returned when a transportByte other than TCP (0x01) or UDP (0x02) is supplied.
	ErrInvalidTransportV4 = errors.New("cipher: invalid v4 transport byte")

	// ErrInvalidHeadPadLen is returned when headPadLen is outside the transport limit (0..255 TCP, 0..63 UDP).
	ErrInvalidHeadPadLen = errors.New("cipher: invalid clientWireNonce headPadLen")

	// ErrNilUserNonceMasks is returned when Modes 1..3 clientWireNonce encoding is invoked without userNonceMasks.
	ErrNilUserNonceMasks = errors.New("cipher: nil user nonce masks for bit-scatter mode")

	sha256K = [64]uint32{
		0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
		0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
		0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
		0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
		0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
		0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
		0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
		0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
	}
)

// MaxHeadPadLen returns the maximum allowed clientWireNonce headPadLen for transportByte
// (255 on TCP, 63 on UDP), or -1 if transportByte is invalid.
func MaxHeadPadLen(transportByte uint8) int {
	switch transportByte {
	case TransportTCPV4:
		return MaxHeadPadLenTCP
	case TransportUDPV4:
		return MaxHeadPadLenUDP
	default:
		return -1
	}
}

// HintMidstate stores the precomputed SHA-256 ipad and opad 64-byte compression
// midstates for HMAC-SHA256(userHintKey, ...).
//
// Its exact size is 64 bytes (one cache line) so contiguous []HintMidstate slices
// fit densely in L1/L2 cache during cold-handshake user discovery.
type HintMidstate struct {
	ipad [8]uint32
	opad [8]uint32
}

// NewHintMidstate precomputes the 64-byte HMAC-SHA256 ipad/opad midstate for userHintKey.
func NewHintMidstate(userHintKey [32]byte) HintMidstate {
	var ipadBlock [64]byte
	var opadBlock [64]byte
	defer func() {
		ZeroBytes(ipadBlock[:])
		ZeroBytes(opadBlock[:])
	}()

	for i := 0; i < 32; i++ {
		ipadBlock[i] = userHintKey[i] ^ 0x36
		opadBlock[i] = userHintKey[i] ^ 0x5c
	}
	for i := 32; i < 64; i++ {
		ipadBlock[i] = 0x36
		opadBlock[i] = 0x5c
	}

	var kw [64]uint32
	defer func() {
		for i := range kw {
			kw[i] = 0
		}
	}()

	initState := [8]uint32{
		sha256Init0, sha256Init1, sha256Init2, sha256Init3,
		sha256Init4, sha256Init5, sha256Init6, sha256Init7,
	}

	var m HintMidstate
	prepareSHA256BlockKW(&ipadBlock, &kw)
	m.ipad = compressSHA256KW(initState, &kw)
	prepareSHA256BlockKW(&opadBlock, &kw)
	m.opad = compressSHA256KW(initState, &kw)
	return m
}

// Zero overwrites all secret midstate words with zero.
func (m *HintMidstate) Zero() {
	if m == nil {
		return
	}
	for i := range m.ipad {
		m.ipad[i] = 0
		m.opad[i] = 0
	}
}

// SumHint computes HMAC-SHA256(userHintKey, [transportByte] || prefix[0:16])
// using the precomputed ipad/opad midstate with zero heap allocations.
func (m *HintMidstate) SumHint(transportByte uint8, prefix [16]byte) [32]byte {
	var kwIn [64]uint32
	prepareHintInnerKW(transportByte, prefix, &kwIn)
	h0, h1, h2, h3 := hmacHintFromMidstate(m, &kwIn)
	var out [32]byte
	binary.BigEndian.PutUint64(out[0:8], h0)
	binary.BigEndian.PutUint64(out[8:16], h1)
	binary.BigEndian.PutUint64(out[16:24], h2)
	binary.BigEndian.PutUint64(out[24:32], h3)
	return out
}

// EncodeClientWireNonce builds a fresh 24-byte ClientHello discovery nonce clientWireNonce[0:24]
// for the given userHintKey, masks (required for Modes 1..3, optional for Modes 0 and 5),
// transportByte (TransportTCPV4 or TransportUDPV4), wireMode in {0, 1, 2, 3, 5},
// and headPadLen (0..255 on TCP, 0..63 on UDP).
func EncodeClientWireNonce(userHintKey [32]byte, masks *UserNonceMasksV4, transportByte, wireMode uint8, headPadLen int) ([ClientWireNonceSize]byte, error) {
	maxHeadPad := MaxHeadPadLen(transportByte)
	if maxHeadPad < 0 {
		return [ClientWireNonceSize]byte{}, fmt.Errorf("%w: 0x%02x", ErrInvalidTransportV4, transportByte)
	}
	if !IsValidWireModeV4(wireMode) {
		return [ClientWireNonceSize]byte{}, fmt.Errorf("%w: %d", ErrInvalidWireModeV4, wireMode)
	}
	if headPadLen < 0 || headPadLen > maxHeadPad {
		return [ClientWireNonceSize]byte{}, fmt.Errorf("%w: %d not in [0, %d]", ErrInvalidHeadPadLen, headPadLen, maxHeadPad)
	}
	if wireMode >= WireMode32 && wireMode <= WireMode48 && masks == nil {
		return [ClientWireNonceSize]byte{}, ErrNilUserNonceMasks
	}

	prefix16, err := GenModePrefix16(wireMode)
	if err != nil {
		return [ClientWireNonceSize]byte{}, err
	}

	var extraRand [3]byte
	if wireMode != WireMode32 {
		rng.ReadBytes(extraRand[:])
	}
	return encodeClientWireNonceWithPrefix(userHintKey, masks, transportByte, wireMode, headPadLen, prefix16, extraRand), nil
}

// encodeClientWireNonceWithPrefix encodes clientWireNonce[0:24] using caller-supplied prefix16 and
// extraRand. Callers must validate transportByte, wireMode, headPadLen, and masks.
func encodeClientWireNonceWithPrefix(
	userHintKey [32]byte,
	masks *UserNonceMasksV4,
	transportByte, wireMode uint8,
	headPadLen int,
	prefix16 [16]byte,
	extraRand [3]byte,
) [ClientWireNonceSize]byte {
	midstate := NewHintMidstate(userHintKey)
	defer midstate.Zero()

	var kwIn [64]uint32
	prepareHintInnerKW(transportByte, prefix16, &kwIn)
	h0, h1, h2, h3 := hmacHintFromMidstate(&midstate, &kwIn)

	var clientWireNonce [ClientWireNonceSize]byte
	copy(clientWireNonce[0:16], prefix16[:])

	switch wireMode {
	case WireModeOff:
		clientWireNonce[16] = extraRand[0]
		clientWireNonce[17] = extraRand[1]
		clientWireNonce[18] = extraRand[2]
		clientWireNonce[19] = byte(headPadLen) ^ byte(h0>>32)
		binary.BigEndian.PutUint32(clientWireNonce[20:24], uint32(h0))
	case WireMode32, WireMode40, WireMode48:
		maskIdx := uint8(h0 >> 24)
		ctrl11 := uint16((h0 >> 32) & 0x7FF)
		mask := mathext.PermuteMask64(masks[maskIdx][wireMode-1], ctrl11)
		padBits := h1 & h2 & h3

		v := (uint32(byte(headPadLen)^byte(h0>>56)) << 24) | (uint32(h0) & 0x00FFFFFF)
		var src uint64
		switch wireMode {
		case WireMode32:
			src = uint64(v)
		case WireMode40:
			src = (uint64(v) << 8) | uint64(extraRand[0])
		case WireMode48:
			src = (uint64(v) << 16) | (uint64(extraRand[0]) << 8) | uint64(extraRand[1])
		}
		chunk2 := mathext.PDEP(src, mask) | (padBits & ^mask)
		binary.BigEndian.PutUint64(clientWireNonce[16:24], chunk2)
	case WireModeASCII:
		clientWireNonce[16] = Base64StdAlphabet[extraRand[0]&63]
		clientWireNonce[17] = Base64StdAlphabet[extraRand[1]&63]
		v36 := (uint64(headPadLen) << 28) | (h0 & 0x0FFFFFFF)
		w36 := v36 ^ (h1 & 0x0000000FFFFFFFFF)
		clientWireNonce[18] = Base64StdAlphabet[(w36>>30)&63]
		clientWireNonce[19] = Base64StdAlphabet[(w36>>24)&63]
		clientWireNonce[20] = Base64StdAlphabet[(w36>>18)&63]
		clientWireNonce[21] = Base64StdAlphabet[(w36>>12)&63]
		clientWireNonce[22] = Base64StdAlphabet[(w36>>6)&63]
		clientWireNonce[23] = Base64StdAlphabet[w36&63]
	}

	return clientWireNonce
}

// ClientWireNonceMatch represents one candidate (WireMode, HeadPadLen) recovered during
// clientWireNonce[0:24] user discovery.
type ClientWireNonceMatch struct {
	WireMode   uint8
	HeadPadLen uint8
}

// ClientWireNonceProbe stores once-per-packet clientWireNonce[0:24] classification features and
// the precomputed SHA-256 inner message schedule shared across all candidate users.
type ClientWireNonceProbe struct {
	TransportByte uint8
	IsBase64      bool
	Pop24         uint8
	CanMode       [6]bool

	tail32 uint32
	chunk2 uint64
	byte19 byte
	w36    uint64
	kwIn   [64]uint32
}

// ClassifyClientWireNonceTCP pre-classifies a 24-byte clientWireNonce prefix read from a streaming
// TCP connection whose total Flight-1 wire length is not yet known.
func ClassifyClientWireNonceTCP(clientWireNonce [ClientWireNonceSize]byte) ClientWireNonceProbe {
	return ClassifyClientWireNonce(TransportTCPV4, clientWireNonce, -1, false)
}

// ClassifyClientWireNonceUDP pre-classifies a complete incoming UDP datagram for cold
// handshake discovery, enforcing per-mode minimum wire lengths and trailing CRLF
// for Mode 5 (ASCII).
func ClassifyClientWireNonceUDP(pkt []byte) ClientWireNonceProbe {
	if len(pkt) < ClientWireNonceSize {
		return ClientWireNonceProbe{TransportByte: TransportUDPV4}
	}
	var clientWireNonce [ClientWireNonceSize]byte
	copy(clientWireNonce[:], pkt[:ClientWireNonceSize])
	endsWithCRLF := len(pkt) >= ClientWireNonceSize+2 && pkt[len(pkt)-2] == '\r' && pkt[len(pkt)-1] == '\n'
	return ClassifyClientWireNonce(TransportUDPV4, clientWireNonce, len(pkt), endsWithCRLF)
}

// ClassifyClientWireNonce pre-classifies clientWireNonce[0:24] for transportByte (TCP or UDP).
//
// If wireLen >= 0, per-mode minimum ClientHello wire lengths are enforced;
// if wireLen < 0 (e.g., streaming TCP after reading only clientWireNonce), length filtering
// is skipped. On UDP, endsWithCRLF must be true for Mode 5 (ASCII).
func ClassifyClientWireNonce(transportByte uint8, clientWireNonce [ClientWireNonceSize]byte, wireLen int, endsWithCRLF bool) ClientWireNonceProbe {
	if transportByte != TransportTCPV4 && transportByte != TransportUDPV4 {
		return ClientWireNonceProbe{}
	}

	w0 := binary.BigEndian.Uint64(clientWireNonce[0:8])
	w1 := binary.BigEndian.Uint64(clientWireNonce[8:16])
	w2 := binary.BigEndian.Uint64(clientWireNonce[16:24])

	isB64 := IsBase64StdBytes(clientWireNonce[:])
	if transportByte == TransportUDPV4 {
		isB64 = isB64 && endsWithCRLF
	}

	p := ClientWireNonceProbe{
		TransportByte: transportByte,
		IsBase64:      isB64,
		Pop24:         uint8(bits.OnesCount64(w0) + bits.OnesCount64(w1) + bits.OnesCount64(w2)),
		tail32:        uint32(w2),
		chunk2:        w2,
		byte19:        clientWireNonce[19],
	}

	if wireLen < 0 {
		p.CanMode[WireModeOff] = true
		p.CanMode[WireMode32] = true
		p.CanMode[WireMode40] = true
		p.CanMode[WireMode48] = true
		p.CanMode[WireModeASCII] = isB64
	} else {
		p.CanMode[WireModeOff] = wireLen >= MinClientHelloWireLenOff
		p.CanMode[WireMode48] = wireLen >= MinClientHelloWireLen48
		p.CanMode[WireMode40] = wireLen >= MinClientHelloWireLen40
		p.CanMode[WireMode32] = wireLen >= MinClientHelloWireLen32
		minASCII := MinClientHelloWireLenASCIITCP
		if transportByte == TransportUDPV4 {
			minASCII = MinClientHelloWireLenASCIIUDP
		}
		p.CanMode[WireModeASCII] = isB64 && wireLen >= minASCII
	}

	if !p.AnyFeasible() {
		return p
	}

	if p.CanMode[WireModeASCII] {
		d0 := uint64(DecodeBase64StdByte(clientWireNonce[18]))
		d1 := uint64(DecodeBase64StdByte(clientWireNonce[19]))
		d2 := uint64(DecodeBase64StdByte(clientWireNonce[20]))
		d3 := uint64(DecodeBase64StdByte(clientWireNonce[21]))
		d4 := uint64(DecodeBase64StdByte(clientWireNonce[22]))
		d5 := uint64(DecodeBase64StdByte(clientWireNonce[23]))
		p.w36 = (d0 << 30) | (d1 << 24) | (d2 << 18) | (d3 << 12) | (d4 << 6) | d5
	}

	var prefix16 [16]byte
	copy(prefix16[:], clientWireNonce[0:16])
	prepareHintInnerKW(transportByte, prefix16, &p.kwIn)
	return p
}

// AnyFeasible reports whether at least one valid v4 wireMode can match this probe.
func (p *ClientWireNonceProbe) AnyFeasible() bool {
	if p == nil {
		return false
	}
	return p.CanMode[WireModeOff] ||
		p.CanMode[WireMode32] ||
		p.CanMode[WireMode40] ||
		p.CanMode[WireMode48] ||
		p.CanMode[WireModeASCII]
}

// MatchCandidate evaluates HMAC-SHA256(userHintKey, [transportByte] || clientWireNonce[0:16])
// once from midstate and tests all feasible wireModes in registers with zero heap
// allocations. Matching (WireMode, HeadPadLen) candidates are written to out[0:n] and
// the match count n (0..5) is returned.
func (p *ClientWireNonceProbe) MatchCandidate(midstate *HintMidstate, masks *UserNonceMasksV4, out *[5]ClientWireNonceMatch) int {
	if p == nil || midstate == nil || out == nil || !p.AnyFeasible() {
		return 0
	}

	h0, h1, h2, h3 := hmacHintFromMidstate(midstate, &p.kwIn)
	isTCP := p.TransportByte == TransportTCPV4
	n := 0

	if p.CanMode[WireModeOff] && p.tail32 == uint32(h0) {
		headPad := p.byte19 ^ byte(h0>>32)
		if isTCP || headPad <= MaxHeadPadLenUDP {
			out[n] = ClientWireNonceMatch{WireMode: WireModeOff, HeadPadLen: headPad}
			n++
		}
	}

	if p.CanMode[WireModeASCII] {
		v36 := (p.w36 ^ h1) & 0x0000000FFFFFFFFF
		if (v36 & 0x0FFFFFFF) == (h0 & 0x0FFFFFFF) {
			headPad := uint8(v36 >> 28)
			if isTCP || headPad <= MaxHeadPadLenUDP {
				out[n] = ClientWireNonceMatch{WireMode: WireModeASCII, HeadPadLen: headPad}
				n++
			}
		}
	}

	if masks != nil && (p.CanMode[WireMode48] || p.CanMode[WireMode40] || p.CanMode[WireMode32]) {
		maskIdx := uint8(h0 >> 24)
		ctrl11 := uint16((h0 >> 32) & 0x7FF)
		padBits := h1 & h2 & h3
		wantHint24 := uint32(h0) & 0x00FFFFFF
		headPadMask := byte(h0 >> 56)
		chunk2 := p.chunk2
		diff := chunk2 ^ padBits
		row := &masks[maskIdx]

		if p.CanMode[WireMode48] {
			mask := mathext.PermuteMask64(row[2], ctrl11)
			if (diff & ^mask) == 0 {
				v := uint32(mathext.PEXT(chunk2, mask) >> 16)
				if (v & 0x00FFFFFF) == wantHint24 {
					headPad := byte(v>>24) ^ headPadMask
					if isTCP || headPad <= MaxHeadPadLenUDP {
						out[n] = ClientWireNonceMatch{WireMode: WireMode48, HeadPadLen: headPad}
						n++
					}
				}
			}
		}

		if p.CanMode[WireMode40] {
			mask := mathext.PermuteMask64(row[1], ctrl11)
			if (diff & ^mask) == 0 {
				v := uint32(mathext.PEXT(chunk2, mask) >> 8)
				if (v & 0x00FFFFFF) == wantHint24 {
					headPad := byte(v>>24) ^ headPadMask
					if isTCP || headPad <= MaxHeadPadLenUDP {
						out[n] = ClientWireNonceMatch{WireMode: WireMode40, HeadPadLen: headPad}
						n++
					}
				}
			}
		}

		if p.CanMode[WireMode32] {
			mask := mathext.PermuteMask64(row[0], ctrl11)
			if (diff & ^mask) == 0 {
				v := uint32(mathext.PEXT(chunk2, mask))
				if (v & 0x00FFFFFF) == wantHint24 {
					headPad := byte(v>>24) ^ headPadMask
					if isTCP || headPad <= MaxHeadPadLenUDP {
						out[n] = ClientWireNonceMatch{WireMode: WireMode32, HeadPadLen: headPad}
						n++
					}
				}
			}
		}
	}

	return n
}

// prepareHintInnerKW precomputes the 64-word SHA-256 (W[i] + K[i]) schedule
// for the single 64-byte inner HMAC block carrying [transportByte] || prefix[0:16].
// Total inner HMAC length is 64 + 17 = 81 bytes = 648 bits.
func prepareHintInnerKW(transportByte uint8, prefix [16]byte, kw *[64]uint32) {
	var w [64]uint32
	w[0] = uint32(transportByte)<<24 | uint32(prefix[0])<<16 | uint32(prefix[1])<<8 | uint32(prefix[2])
	w[1] = uint32(prefix[3])<<24 | uint32(prefix[4])<<16 | uint32(prefix[5])<<8 | uint32(prefix[6])
	w[2] = uint32(prefix[7])<<24 | uint32(prefix[8])<<16 | uint32(prefix[9])<<8 | uint32(prefix[10])
	w[3] = uint32(prefix[11])<<24 | uint32(prefix[12])<<16 | uint32(prefix[13])<<8 | uint32(prefix[14])
	w[4] = uint32(prefix[15])<<24 | 0x00800000
	w[15] = (64 + 17) * 8

	expandSHA256Schedule(&w, kw)
}

func prepareSHA256BlockKW(block *[64]byte, kw *[64]uint32) {
	var w [64]uint32
	for i := 0; i < 16; i++ {
		w[i] = binary.BigEndian.Uint32(block[i*4 : i*4+4])
	}
	expandSHA256Schedule(&w, kw)
}

func expandSHA256Schedule(w, kw *[64]uint32) {
	for i := 0; i < 16; i++ {
		kw[i] = w[i] + sha256K[i]
	}
	for i := 16; i < 64; i++ {
		v1 := w[i-2]
		s1 := bits.RotateLeft32(v1, -17) ^ bits.RotateLeft32(v1, -19) ^ (v1 >> 10)
		v2 := w[i-15]
		s0 := bits.RotateLeft32(v2, -7) ^ bits.RotateLeft32(v2, -18) ^ (v2 >> 3)
		wi := s1 + w[i-7] + s0 + w[i-16]
		w[i] = wi
		kw[i] = wi + sha256K[i]
	}
}

func compressSHA256KW(state [8]uint32, kw *[64]uint32) [8]uint32 {
	a, b, c, d := state[0], state[1], state[2], state[3]
	e, f, g, h := state[4], state[5], state[6], state[7]

	for i := 0; i < 64; i += 8 {
		t1 := h + (bits.RotateLeft32(e, -6) ^ bits.RotateLeft32(e, -11) ^ bits.RotateLeft32(e, -25)) + (((f ^ g) & e) ^ g) + kw[i]
		t2 := (bits.RotateLeft32(a, -2) ^ bits.RotateLeft32(a, -13) ^ bits.RotateLeft32(a, -22)) + ((a & b) | (c & (a | b)))
		d += t1
		h = t1 + t2

		t1 = g + (bits.RotateLeft32(d, -6) ^ bits.RotateLeft32(d, -11) ^ bits.RotateLeft32(d, -25)) + (((e ^ f) & d) ^ f) + kw[i+1]
		t2 = (bits.RotateLeft32(h, -2) ^ bits.RotateLeft32(h, -13) ^ bits.RotateLeft32(h, -22)) + ((h & a) | (b & (h | a)))
		c += t1
		g = t1 + t2

		t1 = f + (bits.RotateLeft32(c, -6) ^ bits.RotateLeft32(c, -11) ^ bits.RotateLeft32(c, -25)) + (((d ^ e) & c) ^ e) + kw[i+2]
		t2 = (bits.RotateLeft32(g, -2) ^ bits.RotateLeft32(g, -13) ^ bits.RotateLeft32(g, -22)) + ((g & h) | (a & (g | h)))
		b += t1
		f = t1 + t2

		t1 = e + (bits.RotateLeft32(b, -6) ^ bits.RotateLeft32(b, -11) ^ bits.RotateLeft32(b, -25)) + (((c ^ d) & b) ^ d) + kw[i+3]
		t2 = (bits.RotateLeft32(f, -2) ^ bits.RotateLeft32(f, -13) ^ bits.RotateLeft32(f, -22)) + ((f & g) | (h & (f | g)))
		a += t1
		e = t1 + t2

		t1 = d + (bits.RotateLeft32(a, -6) ^ bits.RotateLeft32(a, -11) ^ bits.RotateLeft32(a, -25)) + (((b ^ c) & a) ^ c) + kw[i+4]
		t2 = (bits.RotateLeft32(e, -2) ^ bits.RotateLeft32(e, -13) ^ bits.RotateLeft32(e, -22)) + ((e & f) | (g & (e | f)))
		h += t1
		d = t1 + t2

		t1 = c + (bits.RotateLeft32(h, -6) ^ bits.RotateLeft32(h, -11) ^ bits.RotateLeft32(h, -25)) + (((a ^ b) & h) ^ b) + kw[i+5]
		t2 = (bits.RotateLeft32(d, -2) ^ bits.RotateLeft32(d, -13) ^ bits.RotateLeft32(d, -22)) + ((d & e) | (f & (d | e)))
		g += t1
		c = t1 + t2

		t1 = b + (bits.RotateLeft32(g, -6) ^ bits.RotateLeft32(g, -11) ^ bits.RotateLeft32(g, -25)) + (((h ^ a) & g) ^ a) + kw[i+6]
		t2 = (bits.RotateLeft32(c, -2) ^ bits.RotateLeft32(c, -13) ^ bits.RotateLeft32(c, -22)) + ((c & d) | (e & (c | d)))
		f += t1
		b = t1 + t2

		t1 = a + (bits.RotateLeft32(f, -6) ^ bits.RotateLeft32(f, -11) ^ bits.RotateLeft32(f, -25)) + (((g ^ h) & f) ^ h) + kw[i+7]
		t2 = (bits.RotateLeft32(b, -2) ^ bits.RotateLeft32(b, -13) ^ bits.RotateLeft32(b, -22)) + ((b & c) | (d & (b | c)))
		e += t1
		a = t1 + t2
	}

	return [8]uint32{
		state[0] + a,
		state[1] + b,
		state[2] + c,
		state[3] + d,
		state[4] + e,
		state[5] + f,
		state[6] + g,
		state[7] + h,
	}
}

func hmacHintGeneric(m *HintMidstate, kwIn *[64]uint32) (h0, h1, h2, h3 uint64) {
	inner := compressSHA256KW(m.ipad, kwIn)

	// Outer block: 32-byte inner digest || 0x80 || 23 zero bytes || uint64_be(768).
	var w [64]uint32
	var kwOut [64]uint32
	w[0] = inner[0]
	w[1] = inner[1]
	w[2] = inner[2]
	w[3] = inner[3]
	w[4] = inner[4]
	w[5] = inner[5]
	w[6] = inner[6]
	w[7] = inner[7]
	w[8] = 0x80000000
	w[15] = (64 + 32) * 8
	expandSHA256Schedule(&w, &kwOut)

	outer := compressSHA256KW(m.opad, &kwOut)
	h0 = uint64(outer[0])<<32 | uint64(outer[1])
	h1 = uint64(outer[2])<<32 | uint64(outer[3])
	h2 = uint64(outer[4])<<32 | uint64(outer[5])
	h3 = uint64(outer[6])<<32 | uint64(outer[7])
	return h0, h1, h2, h3
}

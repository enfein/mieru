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
	crand "crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"

	"github.com/enfein/mieru/v3/pkg/rng"
	"golang.org/x/crypto/chacha20"
	"golang.org/x/crypto/curve25519"
)

const (
	// VersionV4 is the frozen mieru v4 wire version byte.
	VersionV4 uint8 = 0x04

	// TransportTCPV4 and TransportUDPV4 bind v4 keys, hints, transcripts, and AADs to the transport.
	TransportTCPV4 uint8 = 0x01
	TransportUDPV4 uint8 = 0x02

	// HandshakeTypeTCPV4 and HandshakeTypeUDPV4 identify TCP and UDP ClientHello messages.
	HandshakeTypeTCPV4 uint8 = 0x01
	HandshakeTypeUDPV4 uint8 = 0x02

	// DirAppC2SV4, DirAppS2CV4, and DirEarlyDataV4 bind inner segment AADs to traffic direction and 0-RTT.
	DirAppC2SV4    uint8 = 0x00
	DirAppS2CV4    uint8 = 0x01
	DirEarlyDataV4 uint8 = 0x02

	// Frozen connection-symmetric Outer Wire Armor modes.
	// Must match LowEntropyMode in pkg/appctl/proto/base.proto file.
	// Value 4 (LOW_ENTROPY_MODE_56) is invalid on the wire.
	WireModeOff   uint8 = 0
	WireMode32    uint8 = 1
	WireMode40    uint8 = 2
	WireMode48    uint8 = 3
	WireModeASCII uint8 = 5

	// MaxPDUV4 is the maximum plainPayloadLen + padLen per v4 data-plane segment (16 KiB).
	MaxPDUV4 = 16384

	// EpochDurationSecV4 is the 2-minute duration of each v4 handshake key epoch.
	EpochDurationSecV4 = 120

	// TCPRatchetLimitV4 is the number of TCP segments (2^24) per directional key ratchet epoch.
	// TCP transport key ratchet is implicit.
	TCPRatchetLimitV4 uint64 = 1 << 24

	// UDPPktNumLimitV4 is the hard wire ceiling (2^32 - 1) for UDP datagram packet numbers.
	// UDP transport doesn't support key ratchet.
	UDPPktNumLimitV4 uint64 = (1 << 32) - 1

	// Base64StdAlphabet is the 64-character MIME Base64 alphabet (RFC 4648 §4, no '=' padding).
	Base64StdAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
)

var (
	// ErrInvalidWireModeV4 is returned when a wireMode outside {0, 1, 2, 3, 5} is supplied.
	ErrInvalidWireModeV4 = errors.New("cipher: invalid v4 wire mode")

	// ErrLowOrderX25519Point is returned when an X25519 operation rejects a low-order point or all-zero output.
	ErrLowOrderX25519Point = errors.New("cipher: X25519 low-order point or all-zero shared secret")

	// zeroKeystreamBuf is a read-only zero buffer used to pull ChaCha20 keystream bytes.
	zeroKeystreamBuf [1024]byte

	// base64StdDecodeTable maps every byte to its 6-bit Base64Std index [0..63] or -1 if invalid.
	base64StdDecodeTable [256]int8
)

func init() {
	for i := range base64StdDecodeTable {
		base64StdDecodeTable[i] = -1
	}
	for i := 0; i < len(Base64StdAlphabet); i++ {
		base64StdDecodeTable[Base64StdAlphabet[i]] = int8(i)
	}
}

// ZeroBytes overwrites every byte of b with zero.
func ZeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// ZeroKey32 overwrites all 32 bytes of k with zero.
func ZeroKey32(k *[32]byte) {
	if k == nil {
		return
	}
	for i := range k {
		k[i] = 0
	}
}

// IsValidWireModeV4 reports whether mode is one of the frozen v4 wire modes {0, 1, 2, 3, 5}.
func IsValidWireModeV4(mode uint8) bool {
	return mode <= WireMode48 || mode == WireModeASCII
}

// WireModeChunkBytesV4 returns the inner chunk byte width C = m + 3 for bit-scatter
// modes 1..3, and 0 for all other modes.
func WireModeChunkBytesV4(mode uint8) int {
	if mode >= WireMode32 && mode <= WireMode48 {
		return int(mode) + 3
	}
	return 0
}

// MaskTableNonceV4 returns the frozen 12-byte nonce (0xFF..FF) used to derive
// Modes 1..3 256-entry armor mask tables from a base armor key.
func MaskTableNonceV4() [12]byte {
	return [12]byte{
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	}
}

// IsBase64StdByte reports whether b belongs to Base64StdAlphabet.
func IsBase64StdByte(b byte) bool {
	return base64StdDecodeTable[b] >= 0
}

// DecodeBase64StdByte returns the 6-bit index [0..63] of b in Base64StdAlphabet,
// or -1 if b is not a valid Base64Std character.
func DecodeBase64StdByte(b byte) int8 {
	return base64StdDecodeTable[b]
}

// IsBase64StdBytes reports whether every byte in b belongs to Base64StdAlphabet.
func IsBase64StdBytes(b []byte) bool {
	for _, ch := range b {
		if base64StdDecodeTable[ch] < 0 {
			return false
		}
	}
	return true
}

// HChaCha20 computes the 20-round HChaCha20 PRF (draft-irtf-cfrg-xchacha §2.2)
// mapping a 32-byte key and 16-byte nonce to a 32-byte subkey with zero heap allocations.
func HChaCha20(key [32]byte, nonce [16]byte) [32]byte {
	var (
		x0  uint32 = 0x61707865
		x1  uint32 = 0x3320646e
		x2  uint32 = 0x79622d32
		x3  uint32 = 0x6b206574
		x4         = binary.LittleEndian.Uint32(key[0:4])
		x5         = binary.LittleEndian.Uint32(key[4:8])
		x6         = binary.LittleEndian.Uint32(key[8:12])
		x7         = binary.LittleEndian.Uint32(key[12:16])
		x8         = binary.LittleEndian.Uint32(key[16:20])
		x9         = binary.LittleEndian.Uint32(key[20:24])
		x10        = binary.LittleEndian.Uint32(key[24:28])
		x11        = binary.LittleEndian.Uint32(key[28:32])
		x12        = binary.LittleEndian.Uint32(nonce[0:4])
		x13        = binary.LittleEndian.Uint32(nonce[4:8])
		x14        = binary.LittleEndian.Uint32(nonce[8:12])
		x15        = binary.LittleEndian.Uint32(nonce[12:16])
	)

	for i := 0; i < 10; i++ {
		// Column rounds.
		x0 += x4
		x12 = bits.RotateLeft32(x12^x0, 16)
		x8 += x12
		x4 = bits.RotateLeft32(x4^x8, 12)
		x0 += x4
		x12 = bits.RotateLeft32(x12^x0, 8)
		x8 += x12
		x4 = bits.RotateLeft32(x4^x8, 7)

		x1 += x5
		x13 = bits.RotateLeft32(x13^x1, 16)
		x9 += x13
		x5 = bits.RotateLeft32(x5^x9, 12)
		x1 += x5
		x13 = bits.RotateLeft32(x13^x1, 8)
		x9 += x13
		x5 = bits.RotateLeft32(x5^x9, 7)

		x2 += x6
		x14 = bits.RotateLeft32(x14^x2, 16)
		x10 += x14
		x6 = bits.RotateLeft32(x6^x10, 12)
		x2 += x6
		x14 = bits.RotateLeft32(x14^x2, 8)
		x10 += x14
		x6 = bits.RotateLeft32(x6^x10, 7)

		x3 += x7
		x15 = bits.RotateLeft32(x15^x3, 16)
		x11 += x15
		x7 = bits.RotateLeft32(x7^x11, 12)
		x3 += x7
		x15 = bits.RotateLeft32(x15^x3, 8)
		x11 += x15
		x7 = bits.RotateLeft32(x7^x11, 7)

		// Diagonal rounds.
		x0 += x5
		x15 = bits.RotateLeft32(x15^x0, 16)
		x10 += x15
		x5 = bits.RotateLeft32(x5^x10, 12)
		x0 += x5
		x15 = bits.RotateLeft32(x15^x0, 8)
		x10 += x15
		x5 = bits.RotateLeft32(x5^x10, 7)

		x1 += x6
		x12 = bits.RotateLeft32(x12^x1, 16)
		x11 += x12
		x6 = bits.RotateLeft32(x6^x11, 12)
		x1 += x6
		x12 = bits.RotateLeft32(x12^x1, 8)
		x11 += x12
		x6 = bits.RotateLeft32(x6^x11, 7)

		x2 += x7
		x13 = bits.RotateLeft32(x13^x2, 16)
		x8 += x13
		x7 = bits.RotateLeft32(x7^x8, 12)
		x2 += x7
		x13 = bits.RotateLeft32(x13^x2, 8)
		x8 += x13
		x7 = bits.RotateLeft32(x7^x8, 7)

		x3 += x4
		x14 = bits.RotateLeft32(x14^x3, 16)
		x9 += x14
		x4 = bits.RotateLeft32(x4^x9, 12)
		x3 += x4
		x14 = bits.RotateLeft32(x14^x3, 8)
		x9 += x14
		x4 = bits.RotateLeft32(x4^x9, 7)
	}

	var out [32]byte
	binary.LittleEndian.PutUint32(out[0:4], x0)
	binary.LittleEndian.PutUint32(out[4:8], x1)
	binary.LittleEndian.PutUint32(out[8:12], x2)
	binary.LittleEndian.PutUint32(out[12:16], x3)
	binary.LittleEndian.PutUint32(out[16:20], x12)
	binary.LittleEndian.PutUint32(out[20:24], x13)
	binary.LittleEndian.PutUint32(out[24:28], x14)
	binary.LittleEndian.PutUint32(out[28:32], x15)
	return out
}

// GenerateX25519Keypair generates a fresh RFC 7748 X25519 keypair.
func GenerateX25519Keypair() (priv, pub [32]byte, err error) {
	if _, err = io.ReadFull(crand.Reader, priv[:]); err != nil {
		ZeroKey32(&priv)
		return [32]byte{}, [32]byte{}, fmt.Errorf("cipher: crypto/rand read failed: %w", err)
	}
	pub, err = X25519PublicKey(priv)
	if err != nil {
		ZeroKey32(&priv)
		return [32]byte{}, [32]byte{}, err
	}
	return priv, pub, nil
}

// X25519PublicKey derives the RFC 7748 X25519 public key corresponding to priv.
func X25519PublicKey(priv [32]byte) ([32]byte, error) {
	pubBytes, err := curve25519.X25519(priv[:], curve25519.Basepoint)
	if err != nil {
		return [32]byte{}, fmt.Errorf("cipher: X25519 basepoint mult failed: %w", err)
	}
	var pub [32]byte
	copy(pub[:], pubBytes)
	var zero [32]byte
	if subtle.ConstantTimeCompare(pub[:], zero[:]) == 1 {
		return [32]byte{}, ErrLowOrderX25519Point
	}
	return pub, nil
}

// X25519DH computes the RFC 7748 X25519 shared secret and rejects low-order points
// or an all-zero shared secret in constant time.
func X25519DH(priv, peerPub [32]byte) ([32]byte, error) {
	sharedBytes, err := curve25519.X25519(priv[:], peerPub[:])
	defer ZeroBytes(sharedBytes)
	if err != nil {
		return [32]byte{}, fmt.Errorf("%w: %v", ErrLowOrderX25519Point, err)
	}
	var shared [32]byte
	copy(shared[:], sharedBytes)
	var zero [32]byte
	if subtle.ConstantTimeCompare(shared[:], zero[:]) == 1 {
		return [32]byte{}, ErrLowOrderX25519Point
	}
	return shared, nil
}

// SampleWeightMasks256 deterministically samples 256 64-bit masks of exact Hamming
// weight K in {32, 40, 48} from ChaCha20(key, nonce) starting at block counter 0.
// It panics if weight is not 32, 40, or 48.
func SampleWeightMasks256(key [32]byte, nonce [12]byte, weight int) [256]uint64 {
	if weight != 32 && weight != 40 && weight != 48 {
		panic(fmt.Sprintf("cipher: invalid v4 mask weight %d, want 32, 40, or 48", weight))
	}

	stream, err := chacha20.NewUnauthenticatedCipher(key[:], nonce[:])
	if err != nil {
		panic("cipher: chacha20 init failed: " + err.Error())
	}

	var ksBuf [1024]byte
	defer ZeroBytes(ksBuf[:])
	ksPos := len(ksBuf)

	var table [256]uint64
	var pos [64]uint8

	for idx := 0; idx < 256; idx++ {
		for b := 0; b < 64; b++ {
			pos[b] = uint8(b)
		}
		for i := 0; i < weight; i++ {
			rem := uint32(64 - i)
			limit := (uint32(65536) / rem) * rem
			var w uint32
			for {
				if ksPos >= len(ksBuf) {
					stream.XORKeyStream(ksBuf[:], zeroKeystreamBuf[:])
					ksPos = 0
				}
				w = uint32(binary.BigEndian.Uint16(ksBuf[ksPos : ksPos+2]))
				ksPos += 2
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
	*stream = chacha20.Cipher{}
	return table
}

// DeriveArmorMasksV4 derives the 256-entry weight-8C mask table for Modes 1..3
// using baseArmorKey and the frozen 0xFF..FF nonce.
func DeriveArmorMasksV4(baseArmorKey [32]byte, wireMode uint8) ([256]uint64, error) {
	c := WireModeChunkBytesV4(wireMode)
	if c == 0 {
		return [256]uint64{}, fmt.Errorf("%w: mode %d does not use bit-scatter masks", ErrInvalidWireModeV4, wireMode)
	}
	return SampleWeightMasks256(baseArmorKey, MaskTableNonceV4(), 8*c), nil
}

// GenModePrefix16 generates a 16-byte wireMode-shaped prefix from CSPRNG
// with zero heap allocations.
func GenModePrefix16(wireMode uint8) ([16]byte, error) {
	var out [16]byte
	switch wireMode {
	case WireModeOff:
		rng.ReadBytes(out[:])
		return out, nil
	case WireMode32, WireMode40, WireMode48:
		weight := 8 * WireModeChunkBytesV4(wireMode)
		// Choosing weight set bits out of 64 is equivalent to choosing 64-weight
		// unset bits and inverting, reducing Fisher-Yates draws for Modes 2 and 3.
		sampleCount := weight
		invert := false
		if weight > 32 {
			sampleCount = 64 - weight
			invert = true
		}

		// rnd[0:64] holds rData/rA/rB/rC for both 8-byte chunks;
		// rnd[64:160] holds 96 bytes for Fisher-Yates rejection sampling.
		var rnd [160]byte
		rng.ReadBytes(rnd[:])
		pos := 64

		for chunkIdx := 0; chunkIdx < 2; chunkIdx++ {
			var bitPos [64]uint8
			for b := 0; b < 64; b++ {
				bitPos[b] = uint8(b)
			}
			for i := 0; i < sampleCount; i++ {
				rem := 64 - i
				limit := (256 / rem) * rem
				var v int
				for {
					if pos >= len(rnd) {
						rng.ReadBytes(rnd[64:])
						pos = 64
					}
					v = int(rnd[pos])
					pos++
					if v < limit {
						break
					}
				}
				j := i + (v % rem)
				bitPos[i], bitPos[j] = bitPos[j], bitPos[i]
			}
			var m0 uint64
			for i := 0; i < sampleCount; i++ {
				m0 |= uint64(1) << bitPos[i]
			}
			if invert {
				m0 = ^m0
			}
			base := chunkIdx * 32
			rData := binary.LittleEndian.Uint64(rnd[base : base+8])
			rA := binary.LittleEndian.Uint64(rnd[base+8 : base+16])
			rB := binary.LittleEndian.Uint64(rnd[base+16 : base+24])
			rC := binary.LittleEndian.Uint64(rnd[base+24 : base+32])
			chunk := (rData & m0) | (rA & rB & rC & ^m0)
			binary.BigEndian.PutUint64(out[chunkIdx*8:(chunkIdx+1)*8], chunk)
		}
		return out, nil
	case WireModeASCII:
		rng.ReadBytes(out[:])
		for i := range out {
			out[i] = Base64StdAlphabet[out[i]&63]
		}
		return out, nil
	default:
		return [16]byte{}, fmt.Errorf("%w: %d", ErrInvalidWireModeV4, wireMode)
	}
}

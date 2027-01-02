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

package rng

import (
	crand "crypto/rand"
	"encoding/binary"
	"io"
	"math/bits"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20"
)

const (
	csprngBufSize     = 4096
	csprngReseedBytes = 1 << 20 // Reseed from OS CSPRNG every 1 MiB.
)

// zeroBuf is a read-only zero buffer used to generate ChaCha20 keystream.
var zeroBuf [csprngBufSize]byte

type csprng struct {
	cipher           *chacha20.Cipher
	buf              [csprngBufSize]byte
	pos              int
	bytesUntilReseed int
}

var csprngPool = sync.Pool{
	New: func() any {
		return &csprng{pos: csprngBufSize}
	},
}

func getCSPRNG() *csprng {
	return csprngPool.Get().(*csprng)
}

func putCSPRNG(g *csprng) {
	csprngPool.Put(g)
}

func (g *csprng) reseed() {
	seed := g.buf[:chacha20.KeySize+chacha20.NonceSize]
	if _, err := io.ReadFull(crand.Reader, seed); err != nil {
		for i := range seed {
			seed[i] = 0
		}
		panic("rng: crypto/rand read failed: " + err.Error())
	}
	c, err := chacha20.NewUnauthenticatedCipher(seed[:chacha20.KeySize], seed[chacha20.KeySize:])
	for i := range seed {
		seed[i] = 0
	}
	if err != nil {
		panic("rng: chacha20 init failed: " + err.Error())
	}
	g.cipher = c
	g.bytesUntilReseed = csprngReseedBytes
}

func (g *csprng) refill() {
	if g.cipher == nil || g.bytesUntilReseed <= 0 {
		g.reseed()
	}
	g.cipher.XORKeyStream(g.buf[:], zeroBuf[:])
	g.pos = 0
	g.bytesUntilReseed -= len(g.buf)
}

func (g *csprng) read(p []byte) {
	for len(p) > 0 {
		if g.pos >= len(g.buf) {
			g.refill()
		}
		n := copy(p, g.buf[g.pos:])
		consumed := g.buf[g.pos : g.pos+n]
		for i := range consumed {
			consumed[i] = 0
		}
		g.pos += n
		p = p[n:]
	}
}

func (g *csprng) uint32() uint32 {
	if g.pos+4 > len(g.buf) {
		g.refill()
	}
	b := g.buf[g.pos : g.pos+4]
	v := binary.LittleEndian.Uint32(b)
	binary.LittleEndian.PutUint32(b, 0)
	g.pos += 4
	return v
}

func (g *csprng) uint64() uint64 {
	if g.pos+8 > len(g.buf) {
		g.refill()
	}
	b := g.buf[g.pos : g.pos+8]
	v := binary.LittleEndian.Uint64(b)
	binary.LittleEndian.PutUint64(b, 0)
	g.pos += 8
	return v
}

// uint64n returns a uniform random uint64 in [0, n) without modulo bias,
// using Lemire's rejection-sampling algorithm. Caller must ensure n > 0.
func (g *csprng) uint64n(n uint64) uint64 {
	if n&(n-1) == 0 {
		return g.uint64() & (n - 1)
	}
	hi, lo := bits.Mul64(g.uint64(), n)
	if lo < n {
		thresh := -n % n
		for lo < thresh {
			hi, lo = bits.Mul64(g.uint64(), n)
		}
	}
	return hi
}

// float64 returns a uniform random float64 in [0.0, 1.0).
func (g *csprng) float64() float64 {
	return float64(g.uint64()>>11) / (1 << 53)
}

// readCryptoRand fills b directly from crypto/rand using a chunked buffer so
// callers passing small stack-allocated slices to ReadBytes do not escape.
//
//go:noinline
func readCryptoRand(b []byte) {
	var tmp [csprngBufSize]byte
	for len(b) > 0 {
		n := len(b)
		if n > len(tmp) {
			n = len(tmp)
		}
		if _, err := io.ReadFull(crand.Reader, tmp[:n]); err != nil {
			panic("rng: crypto/rand read failed: " + err.Error())
		}
		copy(b[:n], tmp[:n])
		b = b[n:]
	}
	for i := range tmp {
		tmp[i] = 0
	}
}

// ReadBytes fills b with random bytes from the pooled ChaCha20 CSPRNG seeded
// from crypto/rand, or directly from crypto/rand when len(b) >= 4096.
//
// Please use crypto/rand directly when generating cryptographic secret keys.
func ReadBytes(b []byte) {
	if len(b) == 0 {
		return
	}
	if len(b) >= csprngBufSize {
		readCryptoRand(b)
		return
	}
	g := getCSPRNG()
	g.read(b)
	putCSPRNG(g)
}

// Uint32 returns a uniform cryptographically secure random uint32.
func Uint32() uint32 {
	g := getCSPRNG()
	v := g.uint32()
	putCSPRNG(g)
	return v
}

// NonZeroUint32 returns a uniform cryptographically secure random uint32 in [1, 2^32-1].
func NonZeroUint32() uint32 {
	g := getCSPRNG()
	for {
		if v := g.uint32(); v != 0 {
			putCSPRNG(g)
			return v
		}
	}
}

// Uint64 returns a uniform cryptographically secure random uint64.
func Uint64() uint64 {
	g := getCSPRNG()
	v := g.uint64()
	putCSPRNG(g)
	return v
}

// NonZeroUint64 returns a uniform cryptographically secure random uint64 in [1, 2^64-1].
func NonZeroUint64() uint64 {
	g := getCSPRNG()
	for {
		if v := g.uint64(); v != 0 {
			putCSPRNG(g)
			return v
		}
	}
}

// UniformIntn returns a uniform cryptographically secure random int in [0, n).
// It panics if n <= 0.
func UniformIntn(n int) int {
	if n <= 0 {
		panic("rng: invalid argument to UniformIntn")
	}
	if n == 1 {
		return 0
	}
	g := getCSPRNG()
	v := int(g.uint64n(uint64(n)))
	putCSPRNG(g)
	return v
}

// UniformInt63n returns a uniform cryptographically secure random int64 in [0, n).
// It panics if n <= 0.
func UniformInt63n(n int64) int64 {
	if n <= 0 {
		panic("rng: invalid argument to UniformInt63n")
	}
	if n == 1 {
		return 0
	}
	g := getCSPRNG()
	v := int64(g.uint64n(uint64(n)))
	putCSPRNG(g)
	return v
}

// UniformIntRange returns a uniform cryptographically secure random int in [m, n).
// It panics if m >= n.
func UniformIntRange(m, n int) int {
	if m >= n {
		panic("rng: invalid argument to UniformIntRange")
	}
	span := uint64(int64(n)) - uint64(int64(m))
	if span == 1 {
		return m
	}
	g := getCSPRNG()
	offset := g.uint64n(span)
	putCSPRNG(g)
	return int(int64(uint64(int64(m)) + offset))
}

// UniformIntRange64 returns a uniform cryptographically secure random int64 in [m, n).
// It panics if m >= n.
func UniformIntRange64(m, n int64) int64 {
	if m >= n {
		panic("rng: invalid argument to UniformIntRange64")
	}
	span := uint64(n) - uint64(m)
	if span == 1 {
		return m
	}
	g := getCSPRNG()
	offset := g.uint64n(span)
	putCSPRNG(g)
	return int64(uint64(m) + offset)
}

// UniformDuration returns a uniform cryptographically secure random duration in [lo, hi).
// It panics if lo >= hi.
func UniformDuration(lo, hi time.Duration) time.Duration {
	if lo >= hi {
		panic("rng: invalid argument to UniformDuration")
	}
	return time.Duration(UniformIntRange64(int64(lo), int64(hi)))
}

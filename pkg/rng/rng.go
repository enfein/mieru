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
	"crypto/sha256"
	"encoding/binary"
	"math"
	"os"
	"sync"
	"time"

	"github.com/enfein/mieru/v3/pkg/version"
)

var fixed sync.Map
var fixedV sync.Map

// Intn returns a random int from [0, n) with scale down distribution.
func Intn(n int) int {
	if n < 0 {
		panic("rng: invalid argument to Intn")
	}
	if n == 0 {
		return 0
	}
	g := getCSPRNG()
	u := g.uint64n(uint64(n) + 1)
	s := scaleDown(g)
	putCSPRNG(g)
	res := int(float64(u) * s)
	if res < 0 || res >= n {
		res = n - 1
	}
	return res
}

// Int63n returns a random int64 from [0, n) with scale down distribution.
func Int63n(n int64) int64 {
	if n < 0 {
		panic("rng: invalid argument to Int63n")
	}
	if n == 0 {
		return 0
	}
	g := getCSPRNG()
	u := g.uint64n(uint64(n) + 1)
	s := scaleDown(g)
	putCSPRNG(g)
	res := int64(float64(u) * s)
	if res < 0 || res >= n {
		res = n - 1
	}
	return res
}

// IntRange returns a random int from [m, n) with scale down distribution.
func IntRange(m, n int) int {
	return m + Intn(n-m)
}

// IntRange64 returns a random int64 from [m, n) with scale down distribution.
func IntRange64(m, n int64) int64 {
	return m + Int63n(n-m)
}

// RandTime returns a random time from [begin, end) with scale down distribution.
func RandTime(begin, end time.Time) time.Time {
	beginNano := begin.UnixNano()
	endNano := end.UnixNano()
	randNano := IntRange64(beginNano, endNano)
	randSec := randNano / 1000000000
	randNano = randNano % 1000000000
	return time.Unix(randSec, randNano)
}

// Uint32WithBits returns a random uint32 with exactly n bits set to 1.
// It panics if n is outside [0, 32].
func Uint32WithBits(n int) uint32 {
	if n < 0 || n > 32 {
		panic("number of set bits must be between 0 and 32")
	}

	var bitPositions [32]uint32
	for i := range bitPositions {
		bitPositions[i] = uint32(i)
	}

	var result uint32
	g := getCSPRNG()
	for i := 0; i < n; i++ {
		j := i + int(g.uint64n(uint64(len(bitPositions)-i)))
		bitPositions[i], bitPositions[j] = bitPositions[j], bitPositions[i]
		result |= uint32(1) << bitPositions[i]
	}
	putCSPRNG(g)
	return result
}

// FixedInt returns an integer in [0, n) that stays the same
// if the same hint is provided.
//
// The returned value is not bigger than math.MaxInt32.
//
// This function uses an internal hint cache to accelerate look up.
func FixedInt(n int, hint string) int {
	if n <= 0 {
		return 0
	}
	v, ok := fixed.Load(hint)
	if !ok {
		b := sha256.Sum256([]byte(hint))
		b[0] = b[0] & 0b01111111
		v = int(binary.BigEndian.Uint32(b[:4]))
		fixed.Store(hint, v)
	}
	return v.(int) % n
}

// FixedIntV returns an integer in [0, n) that stays the same
// if the same hint is provided in the same mieru version.
//
// The returned value is not bigger than math.MaxInt32.
//
// This function uses an internal hint cache to accelerate look up.
func FixedIntV(n int, hint string) int {
	if n <= 0 {
		return 0
	}
	v, ok := fixedV.Load(hint)
	if !ok {
		seed := hint + " " + version.AppVersion
		b := sha256.Sum256([]byte(seed))
		b[0] = b[0] & 0b01111111
		v = int(binary.BigEndian.Uint32(b[:4]))
		fixedV.Store(hint, v)
	}
	return v.(int) % n
}

// FixedIntVH returns an integer in [0, n) that stays the same
// on the same host in the same mieru version.
//
// The returned value is not bigger than math.MaxInt32.
func FixedIntVH(n int) int {
	hostName, _ := os.Hostname()
	return FixedIntV(n, hostName)
}

// scaleDown returns a random number from [0.0, 1.0), where
// a smaller number has higher probability to occur compared to a bigger number.
func scaleDown(g *csprng) float64 {
	base := g.float64()
	return math.Sqrt(base * base * base)
}

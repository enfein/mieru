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

//go:build arm64 && !purego

package cipher

import "golang.org/x/sys/cpu"

var useSHA2ARM64 = cpu.ARM64.HasSHA2

//go:noescape
func hmacHintSHA2ARM64(m *HintMidstate, kwIn *[64]uint32, out *[8]uint32)

func hmacHintFromMidstate(m *HintMidstate, kwIn *[64]uint32) (h0, h1, h2, h3 uint64) {
	if useSHA2ARM64 {
		var out [8]uint32
		hmacHintSHA2ARM64(m, kwIn, &out)
		h0 = uint64(out[0])<<32 | uint64(out[1])
		h1 = uint64(out[2])<<32 | uint64(out[3])
		h2 = uint64(out[4])<<32 | uint64(out[5])
		h3 = uint64(out[6])<<32 | uint64(out[7])
		return h0, h1, h2, h3
	}
	return hmacHintGeneric(m, kwIn)
}

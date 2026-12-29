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

package mathext

import (
	mrand "math/rand"
	"testing"

	"golang.org/x/sys/cpu"
)

func TestBMI2Implementations(t *testing.T) {
	if !cpu.X86.HasBMI2 {
		t.Skip("CPU does not support BMI2")
	}

	edgeCases := [][2]uint64{
		{0, 0},
		{^uint64(0), 0},
		{0, ^uint64(0)},
		{^uint64(0), ^uint64(0)},
		{1, 1 << 63},
		{1 << 63, 1 << 63},
		{0x0123456789abcdef, 0x5555555555555555},
		{0x0123456789abcdef, 0xaaaaaaaaaaaaaaaa},
	}
	for _, tc := range edgeCases {
		x, mask := tc[0], tc[1]
		if got, want := pdepGeneric(x, mask), pdepBMI2(x, mask); got != want {
			t.Fatalf("pdepGeneric(%#x, %#x) = %#x, pdepBMI2 = %#x", x, mask, got, want)
		}
		if got, want := pextGeneric(x, mask), pextBMI2(x, mask); got != want {
			t.Fatalf("pextGeneric(%#x, %#x) = %#x, pextBMI2 = %#x", x, mask, got, want)
		}
	}

	r := mrand.New(mrand.NewSource(0))
	for i := 0; i < 10_000; i++ {
		x := r.Uint64()
		mask := r.Uint64()

		wantPDEP := pdepReference(x, mask)
		bmi2PDEP := pdepBMI2(x, mask)
		if bmi2PDEP != wantPDEP {
			t.Fatalf("pdepBMI2(%#x, %#x) = %#x, want %#x", x, mask, bmi2PDEP, wantPDEP)
		}
		if genPDEP := pdepGeneric(x, mask); genPDEP != bmi2PDEP {
			t.Fatalf("pdepGeneric(%#x, %#x) = %#x, pdepBMI2 = %#x", x, mask, genPDEP, bmi2PDEP)
		}

		wantPEXT := pextReference(x, mask)
		bmi2PEXT := pextBMI2(x, mask)
		if bmi2PEXT != wantPEXT {
			t.Fatalf("pextBMI2(%#x, %#x) = %#x, want %#x", x, mask, bmi2PEXT, wantPEXT)
		}
		if genPEXT := pextGeneric(x, mask); genPEXT != bmi2PEXT {
			t.Fatalf("pextGeneric(%#x, %#x) = %#x, pextBMI2 = %#x", x, mask, genPEXT, bmi2PEXT)
		}
	}
}

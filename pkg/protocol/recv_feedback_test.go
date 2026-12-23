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

package protocol

import "testing"

func TestRecvFeedbackGap(t *testing.T) {
	var f recvFeedback
	if !f.urgent(11, 10, 10, true) || f.urgent(11, 10, 10, true) || f.urgent(12, 10, 10, false) {
		t.Fatal("only fresh evidence should expedite a gap ACK")
	}
	if !f.urgent(10, 10, 12, true) || f.urgent(13, 12, 12, true) {
		t.Fatal("short reorder should expedite recovery and delay the next shallow gap")
	}
	for _, seq := range []uint32{14, 20, 21} {
		if !f.urgent(seq, 12, 12, true) {
			t.Fatalf("missed growing gap at %d", seq)
		}
	}
	if f.urgent(22, 12, 12, true) || !f.urgent(12, 12, 15, true) {
		t.Fatal("bound duplicate ACK burst but signal partial recovery")
	}
}

func TestRecvCreditPressure(t *testing.T) {
	const n = segmentTreeCapacity
	if recvCredit(0, 3*n/4) != n/4 || recvCredit(n/4, 0) != 3*n/4 {
		t.Fatal("uncongested reader lost credit")
	}
	if recvCredit(3*n/4, 0) >= n/4 {
		t.Fatal("no pressure discount")
	}
	if recvCredit(n-1, 1) != 0 || recvCredit(n-1, 0) != 1 {
		t.Fatal("final slot must reopen")
	}
	prev := 0
	for queued := n; queued >= 0; queued-- {
		credit := recvCredit(queued, 0)
		if credit < prev || credit > n-queued {
			t.Fatalf("invalid credit %d with %d queued", credit, queued)
		}
		prev = credit
	}
}

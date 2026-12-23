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

import (
	"testing"
	"time"
)

func TestARTRoundFeedback(t *testing.T) {
	var c artController
	check := func(want int) {
		t.Helper()
		c.credit(2 * artReplicaCost)
		if _, got := c.plan(0, 40*time.Millisecond, 20, 1); got != want {
			t.Fatalf("planned %d extras, want %d", got, want)
		}
	}
	check(0)
	c.observe(true, 1)
	check(1)
	c.observe(true, 2)
	check(2)

	// Three successes in five rounds: E = 1.8. The fourth brings E to
	// exactly 2. A success counts once even if both extras were cancelled.
	for i := 0; i < 3; i++ {
		c.observe(false, 1)
	}
	check(2)
	c.observe(false, 1)
	check(1)
	for i := 4; i < artWindow-1; i++ {
		c.observe(false, 2)
	}
	check(1)
	c.observe(false, 2)
	check(0)
}

func TestARTBudgetLimitsOverlappingRounds(t *testing.T) {
	var c artController
	plan := func(want int) {
		t.Helper()
		if _, got := c.plan(0, 20*time.Millisecond, 8, 2); got != want {
			t.Fatalf("reserved %d extras, want %d", got, want)
		}
	}
	c.observe(true, 1)
	c.credit(artReplicaCost - 1)
	plan(0)
	c.observe(true, 1) // no evidence yet that two copies are inadequate
	c.credit(1 + artReplicaCost)
	plan(1)
	c.observe(true, 2)
	plan(1)
	plan(0)
	c.credit(1000 * artReplicaCost)
	for i := 0; i < artCreditCap/artReplicaCost; i += 2 {
		plan(2)
	}
	plan(0)
}

func TestARTBurstHistoryAndSeparation(t *testing.T) {
	const rtt = 80 * time.Millisecond
	var c artController
	c.credit(artCreditCap)
	c.plan(0, rtt, 80, 20) // observed before any retransmission failed
	c.observe(true, 1)
	c.observe(true, 2)
	check := func(now int64, flight, burst int, window time.Duration) {
		t.Helper()
		c.credit(2 * artReplicaCost)
		offsets, n := c.plan(now, rtt, flight, burst)
		// Verify the whole support of the random schedule without relying
		// on a particular random sequence or a wall clock.
		if n != 2 || offsets[0] < window/4 || offsets[0] >= window/2 || offsets[1] < 3*window/4 || offsets[1] >= window {
			t.Fatalf("at %d us, got %d extras at %v, want separated slots in %v", now, n, offsets, window)
		}
	}
	for i := 0; i < 2*artBurstRTTs; i++ {
		check(int64(i), 80, 1, 40*time.Millisecond)
	}
	check((artBurstRTTs-1)*rtt.Microseconds(), 80, 1, 40*time.Millisecond)
	check(artBurstRTTs*rtt.Microseconds(), 80, 1, 4*time.Millisecond)
	check(artBurstRTTs*rtt.Microseconds(), 8, 20, rtt)
	check(3*artBurstRTTs*rtt.Microseconds(), 80, 1, 4*time.Millisecond)
}

func TestARTShortRTT(t *testing.T) {
	var c artController
	c.observe(true, 1)
	c.observe(true, 2)
	c.credit(2 * artReplicaCost)
	if _, n := c.plan(0, time.Microsecond, 2, 1); n != 0 {
		t.Fatal("no representable offset strictly inside one microsecond")
	}
	offsets, n := c.plan(0, 4*time.Microsecond, 2, 1)
	if n != 2 || offsets[0] != time.Microsecond || offsets[1] != 3*time.Microsecond {
		t.Fatalf("got %d extras at %v, want two distinct deadlines inside RTT", n, offsets)
	}
}

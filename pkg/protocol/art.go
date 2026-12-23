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
	"math/bits"
	mrand "math/rand"
	"time"

	"github.com/enfein/mieru/v3/pkg/mathext"
	"github.com/enfein/mieru/v3/pkg/metrics"
)

const (
	artWindow      = 10 // completed retransmission rounds
	artBurstRTTs   = 8
	artReplicaCost = 16 // newly acknowledged segments per extra copy
	artCreditCap   = 4 * artReplicaCost
)

var (
	artRoundFailures  = metrics.RegisterMetric("udp recovery", "ARTRoundFailures", metrics.COUNTER)
	artRoundSuccesses = metrics.RegisterMetric("udp recovery", "ARTRoundSuccesses", metrics.COUNTER)
	artBudgetDenied   = metrics.RegisterMetric("udp recovery", "ARTExtrasDeniedByBudget", metrics.COUNTER)
)

// Adapted from ART (ICNP '23), https://icnp23.cs.ucr.edu/assets/papers/icnp23-final36.pdf.
// Unlike QUIC, Mieru reports only the first gap, not per-copy delivery.
// artController is local to one server UDP session. The session serializes
// feedback and planning; the zero value uses ordinary retransmission.
type artController struct {
	failures uint16 // newest round in the low bit
	rounds   int
	extra    int
	budget   int

	burstStart int64 // start of the current RTT bucket, Unix microseconds
	bucket     int
	bursts     [artBurstRTTs]uint16
}

// observe records one outcome, regardless of how many copies actually went
// out. A cumulative ACK cannot tell us which (or how many) arrived. Use the
// fraction of failed rounds as a proxy, not a per-copy loss measurement.
func (c *artController) observe(failed bool, copies int) {
	c.failures = (c.failures << 1) & ((1 << artWindow) - 1)
	if failed {
		c.failures |= 1
		artRoundFailures.Add(1)
	} else {
		artRoundSuccesses.Add(1)
	}
	c.rounds = mathext.Min(c.rounds+1, artWindow)

	// ART (ICNP '23), Eq. 6: compare E = R * (1 - p) with 1 and 2
	// without division. Don't raise R on evidence from an older, smaller
	// plan or a budget-limited round that never tried the current level.
	r := 1 + c.extra
	successes := c.rounds - bits.OnesCount16(c.failures)
	switch {
	case r*successes < c.rounds && copies >= r && c.extra < 2:
		c.extra++
	case r*successes >= 2*c.rounds:
		c.extra--
	}
}

// credit allows at most one extra per 16 delivered segments, with no startup
// allowance. Even a long clean transfer can bank only four extras.
func (c *artController) credit(delivered int) {
	c.budget += mathext.Min(delivered, artCreditCap-c.budget)
}

// plan follows the primary retransmission. Charge at reservation, not at
// transmission: overlapping plans cannot overspend, even if later cancelled.
func (c *artController) plan(now int64, rtt time.Duration, flight int, burst int) (offsets [2]time.Duration, n int) {
	us := rtt.Microseconds()
	if us < 2 {
		return
	}
	c.recordBurst(now, us, burst)
	if c.extra == 0 {
		return
	}
	n = mathext.Min(c.extra, c.budget/artReplicaCost)
	if n < c.extra {
		artBudgetDenied.Add(int64(c.extra - n))
	}
	if n == 0 {
		return
	}
	if us < 4 {
		n = 1 // room for only one two-microsecond slot
	}
	c.budget -= n * artReplicaCost

	// Eq. 7: min(BDP, 2 * Bmax) packet cycles. Keep a timer-resolution
	// floor for small bursts at high rates, but never exceed one RTT.
	peak := burst
	for _, b := range c.bursts {
		peak = mathext.Max(peak, int(b))
	}
	flight = mathext.Max(1, flight)
	cycles := mathext.Min(flight, 2*peak)
	escape := rtt / time.Duration(flight) * time.Duration(cycles)
	escape = mathext.Min(rtt, mathext.Max(escape, time.Duration(2*n)*time.Millisecond))

	// Randomize within the latter half of each slot. Adjacent copies,
	// including the primary at zero, are always at least half a slot apart.
	half := escape.Microseconds() / int64(2*n)
	for i := 0; i < n; i++ {
		offsets[i] = time.Duration(int64(2*i+1)*half+mrand.Int63n(half)) * time.Microsecond
	}
	return
}

// Keep a peak per RTT, including bursts seen while redundancy was disabled.
// A busy RTT must not evict older bursts merely by sending more packets.
func (c *artController) recordBurst(now, rtt int64, burst int) {
	elapsed := (now - c.burstStart) / rtt
	if elapsed >= artBurstRTTs || now < c.burstStart {
		c.bursts = [artBurstRTTs]uint16{}
		c.burstStart = now
	} else {
		for ; elapsed > 0; elapsed-- {
			c.bucket = (c.bucket + 1) % artBurstRTTs
			c.bursts[c.bucket] = 0
			c.burstStart += rtt
		}
	}
	c.bursts[c.bucket] = mathext.Max(c.bursts[c.bucket], uint16(burst))
}

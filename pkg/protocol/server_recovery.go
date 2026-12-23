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
	"fmt"
	"time"

	"github.com/enfein/mieru/v3/pkg/mathext"
	"github.com/enfein/mieru/v3/pkg/metrics"
	"github.com/enfein/mieru/v3/pkg/stderror"
)

var (
	fastRepairs      = metrics.RegisterMetric("udp recovery", "FastRepairs", metrics.COUNTER)
	partialRepairs   = metrics.RegisterMetric("udp recovery", "PartialRepairs", metrics.COUNTER)
	artCopies        = metrics.RegisterMetric("udp recovery", "ReplicaPackets", metrics.COUNTER)
	windowDrops      = metrics.RegisterMetric("udp recovery", "ReceiveWindowDrops", metrics.COUNTER)
	windowStalls     = metrics.RegisterMetric("udp recovery", "ZeroWindowEvents", metrics.COUNTER)
	retransmitBytes  = metrics.RegisterMetric("udp recovery", "RetransmitPayloadBytes", metrics.COUNTER)
	probeTimeouts    = metrics.RegisterMetric("udp recovery", "ProbeTimeouts", metrics.COUNTER)
	hardTimeouts     = metrics.RegisterMetric("udp recovery", "HardTimeouts", metrics.COUNTER)
	spuriousTimeouts = metrics.RegisterMetric("udp recovery", "LikelySpuriousTimeouts", metrics.COUNTER)
	recoveryEpochs   = metrics.RegisterMetric("udp recovery", "RecoveryEpochs", metrics.COUNTER)
	rttSamples       = metrics.RegisterMetric("udp recovery", "RTTSamples", metrics.COUNTER)
	pacedBursts      = metrics.RegisterMetric("udp recovery", "PacingDeferrals", metrics.COUNTER)
)

// The wire ACK identifies the first hole, not individual packet numbers.
// Track just that logical segment's repair round. ACK progress retires every
// queued copy of the old head, without a timer/goroutine per segment.
type serverRecovery struct {
	art             artController
	adjacentUntil   uint32 // exclusive end of the last bounded burst repair
	sweepEnd        uint32 // frozen recovery boundary for a sustained burst
	due             [2]int64
	copies          int
	nextSample      int64
	highest         uint32 // exclusive, sent (not merely queued)
	acked           uint32
	dup             int
	repair          bool
	partial         bool
	probe           probeState
	forwardDeadline int64
	resumeStartup   bool
	startupRetried  bool
	prr             recoveryWindow
	pace            sendPacer
}

type probeState uint8

const (
	noProbe probeState = iota
	awaitingProgress
	checkingProgress
)

// Segment units, as in Mieru's cwnd. Estimate delivered data conservatively
// for cumulative ACKs (RFC 9937, non-SACK). Never spend a duplicate twice.
type recoveryWindow struct {
	end                                                   uint32
	flight, target, delivered, sent, estimated, allowance int
	burst                                                 int
	hard                                                  bool
}

func (w *recoveryWindow) active() bool { return w.flight > 0 }

func (w *recoveryWindow) onACK(n, outstanding int) {
	if n == 0 {
		if w.delivered >= w.flight || w.estimated >= outstanding {
			return
		}
		n = 1
		w.estimated++
	} else {
		overlap := mathext.Min(n, w.estimated)
		w.estimated -= overlap
		n -= overlap
	}
	if n <= 0 {
		return
	}
	w.delivered += n
	pipe := mathext.Max(0, outstanding-w.estimated)
	if pipe > w.target {
		w.allowance = mathext.Max(0, (w.delivered*w.target+w.flight-1)/w.flight-w.sent)
	} else {
		w.allowance = mathext.Max(w.delivered-w.sent, n)
		w.allowance = mathext.Min(w.allowance, w.target-pipe)
	}
}

func (w *recoveryWindow) charge() {
	if w.active() {
		w.sent++
		if w.allowance > 0 {
			w.allowance--
		}
	}
}

// Pace in small groups to tolerate scheduler granularity. Tokens do not
// accumulate beyond a single burst, even after an idle interval.
type sendPacer struct {
	at          int64
	tokens      float64
	deliveredAt int64
	delivered   int
	rate        float64 // segments per microsecond during repeated loss
}

func (p *sendPacer) onDelivery(now int64, n int, rtt time.Duration) {
	if p.deliveredAt == 0 {
		p.deliveredAt = now
		return
	}
	p.delivered += n
	if dt := now - p.deliveredAt; dt >= mathext.Max(int64(1000), rtt.Microseconds()) {
		sample := float64(p.delivered) / float64(dt)
		if p.rate == 0 {
			p.rate = sample
		} else {
			p.rate = .75*p.rate + .25*sample
		}
		p.deliveredAt = now
		p.delivered = 0
	}
}

func (p *sendPacer) refill(now int64, cwnd int, rtt time.Duration, slow, limited bool) float64 {
	gain := 1.25
	if slow {
		gain = 2
	}
	rate := gain * float64(cwnd) / float64(mathext.Max(int64(1000), rtt.Microseconds()))
	if limited && p.rate > 0 {
		rate = mathext.Min(rate, p.rate)
	}
	// At most about two milliseconds of credit, with room for small RPCs.
	capacity := mathext.Mid(4., rate*2000., 32.)
	if p.at == 0 || now < p.at {
		p.tokens = 16
	} else {
		p.tokens = mathext.Min(capacity, p.tokens+float64(now-p.at)*rate)
	}
	p.at = now
	return rate
}

func (s *Session) serverAck(das *dataAckStruct) {
	s.oLock.Lock()
	defer s.oLock.Unlock()
	r := &s.recovery
	ack := das.unAckSeq
	if ack < r.acked || ack > r.highest {
		return
	}
	oldWindow := s.remoteWindowSize.Swap(uint32(das.windowSize))
	if oldWindow > 0 && das.windowSize == 0 {
		windowStalls.Add(1)
	}
	n := int(ack - r.acked)
	standalone := isAckProtocol(das.Protocol())
	duplicate := n == 0 && standalone && r.highest > r.acked && das.windowSize > 0 && oldWindow != 0
	if n == 0 && !duplicate {
		if oldWindow == 0 && das.windowSize > 0 {
			s.noteCloseProgress()
			s.wakePacketOutput()
		}
		return
	}
	now := s.clock.Now().UnixMicro()
	var sample int64
	ambiguous := false
	for i := 0; i < n; i++ {
		seg, ok := s.sendBuf.DeleteMinIf(func(seg *segment) bool { return seg.Protocol() != closeSessionRequest })
		if !ok {
			break
		}
		// A cumulative ACK is a single timing event. Never sample retransmits
		// or a group whose delivery could have been delayed by a repaired hole.
		if seg.txCount != 1 {
			ambiguous = true
		}
		sample = now - seg.txTime
	}
	if n > 0 {
		if !ambiguous && sample > 0 && now >= r.nextSample {
			s.rttStat.UpdateRTT(time.Duration(sample) * time.Microsecond)
			r.nextSample = now + s.rttStat.SmoothedRTT().Microseconds()/8
			rttSamples.Add(1)
		}
		r.acked = ack
		r.dup = 0
		r.repair = false
		r.partial = false
		r.pace.onDelivery(now, n, s.rttStat.SmoothedRTT())
		r.art.credit(n)
		if r.copies > 0 {
			r.art.observe(false, r.copies)
			r.copies = 0
			r.due = [2]int64{}
		}
		s.noteCloseProgress()
	} else {
		r.dup++
	}
	w := &r.prr
	if w.active() {
		switch {
		case ack >= w.end:
			// Data beyond the recovery boundary is a fresh flight.
			fresh := int(ack - w.end)
			for i := 0; i < fresh; i++ {
				s.cubicSendAlgorithm.OnAck()
			}
			// A full ACK alone cannot distinguish a delayed ACK from a real loss.
			if r.probe == awaitingProgress {
				s.cubicSendAlgorithm.OnLoss()
			}
			if r.probe == checkingProgress && n > 0 {
				spuriousTimeouts.Add(1)
			}
			// A first isolated gap during startup is not a reliable path
			// capacity estimate. Probe again from the reduced window only
			// once, and never after a hard timeout or queueing signal.
			if r.resumeStartup && !w.hard && s.startupDelayStable() {
				s.cubicSendAlgorithm.ResumeStartup()
				r.startupRetried = true
			}
			r.resumeStartup = false
			r.sweepEnd = 0
			r.probe = noProbe
			*w = recoveryWindow{}
		case r.probe != noProbe:
			switch {
			case duplicate:
				s.confirmTimeout()
				if r.copies == 0 {
					r.repair = true
					r.partial = true
				}
			case r.probe == awaitingProgress && s.sendQueue.Len() > 0 && das.windowSize > 0:
				// F-RTO: allow at most two fresh segments and wait for the next ACK.
				r.probe = checkingProgress
				w.allowance = 2
				r.forwardDeadline = now + s.rttStat.RTO().Microseconds()
			case r.probe == checkingProgress:
				spuriousTimeouts.Add(1)
				r.probe = noProbe
				*w = recoveryWindow{}
			default:
				s.confirmTimeout()
				r.repair = true
				r.partial = true
			}
		default:
			// Every advancing ACK short of the recovery boundary is a partial
			// ACK, not a SafeACK. Do not open extra credit until recovery ends.
			w.onACK(n, s.sendBuf.Len())
			if n > 0 {
				// A partial ACK inside the original flight exposes the next hole.
				r.repair = ack >= r.adjacentUntil
				r.partial = r.repair
				if n == 1 || (r.adjacentUntil > 0 && ack == r.adjacentUntil) {
					w.burst++
				} else {
					w.burst = 1
				}
				if w.burst >= 3 && w.end > ack && r.sweepEnd == 0 {
					// Persistent holes after a group repair: do not wait a
					// full RTT per missing datagram on a deep loss burst.
					r.sweepEnd = w.end
					r.adjacentUntil = ack
				}
			}
		}
	} else if n > 0 {
		for i := 0; i < n; i++ {
			s.cubicSendAlgorithm.OnAck()
		}
	}
	if duplicate && r.dup >= earlyRetransmission && r.copies == 0 && r.probe == noProbe && ack >= r.adjacentUntil {
		r.repair = true
	}
	if n > 0 || r.repair || s.sendQueue.Len() > 0 {
		s.wakePacketOutput()
	}
}

func (s *Session) confirmTimeout() {
	r := &s.recovery
	r.probe = noProbe
	if !r.prr.hard {
		r.prr.target = int(s.cubicSendAlgorithm.OnTimeout())
		r.prr.hard = true
		r.prr.allowance = 0
		hardTimeouts.Add(1)
	}
}

func (s *Session) startupDelayStable() bool {
	minRTT := s.rttStat.MinRTT()
	return minRTT > 0 && s.rttStat.SmoothedRTT() <= minRTT+mathext.Max(3*time.Millisecond, minRTT/8)
}

func (s *Session) beginRepair(now int64, head *segment, rtt time.Duration) {
	r := &s.recovery
	w := &r.prr
	timedOut := !r.repair
	if r.copies > 0 {
		r.art.observe(true, r.copies)
	}
	if !w.active() {
		*w = recoveryWindow{flight: s.sendBuf.Len(), end: r.highest, burst: 1}
		recoveryEpochs.Add(1)
		if timedOut {
			// One probe before declaring a congestion timeout, not one per timer.
			r.probe = awaitingProgress
			probeTimeouts.Add(1)
			w.target = minWindowSize
		} else {
			r.resumeStartup = !r.startupRetried && s.cubicSendAlgorithm.InSlowStart() && s.startupDelayStable()
			w.target = int(s.cubicSendAlgorithm.OnLoss())
			fastRepairs.Add(1)
		}
	} else if timedOut {
		s.confirmTimeout()
	} else if r.partial {
		partialRepairs.Add(1)
	}
	r.dup = 0
	r.repair = false
	r.partial = false
	r.due = [2]int64{}
	r.copies = 1
	s.preparePacketSegmentTx(head, now)
	// Do not send speculative replicas of a probe, control or close packet.
	if r.probe != noProbe || !isDataProtocol(head.Protocol()) || s.remoteWindowSize.Load() == 0 {
		return
	}
	offsets, n := r.art.plan(now, rtt, w.flight, w.burst)
	for i := 0; i < n; i++ {
		r.due[i] = now + offsets[i].Microseconds()
	}
}

func (s *Session) sendServerPackets() bool {
	s.oLock.Lock()
	finished, err := s.serverOutputLocked()
	s.oLock.Unlock()
	if err != nil {
		s.failOutput(err)
		return false
	}
	if finished {
		s.finalizeClose()
		return false
	}
	return true
}

// Cumulative ACKs cannot enumerate a burst. Once two successive gaps
// are adjacent, repair a bounded prefix from the same flight rather than
// paying an RTT per segment. Never replay the entire outstanding window.
func (s *Session) repairAdjacent(now int64) error {
	r := &s.recovery
	w := &r.prr
	if w.burst < 2 || r.probe != noProbe || r.sweepEnd != 0 || s.remoteWindowSize.Load() == 0 {
		return nil
	}
	limit := mathext.Min(6, mathext.Min(int(r.pace.tokens), w.flight/8))
	if limit <= 0 {
		return nil
	}
	var err error
	s.sendBuf.Ascend(func(seg *segment) bool {
		seq, _ := seg.Seq()
		if seq == r.acked {
			return true
		}
		if seq >= w.end || seg.txCount != 1 || !isDataProtocol(seg.Protocol()) {
			return false
		}
		s.preparePacketSegmentTx(seg, now)
		if err = s.output(seg, s.RemoteAddr()); err != nil {
			return false
		}
		retransmitBytes.Add(int64(len(seg.payload)))
		w.charge()
		r.pace.tokens--
		r.adjacentUntil = seq + 1
		limit--
		return limit > 0
	})
	return err
}

// In the absence of SACK, sweep only an expired prefix from the original
// flight once. Fresh cumulative ACKs skip any data no longer outstanding.
func (s *Session) sweepExpired(now int64) (int64, error) {
	r := &s.recovery
	if r.sweepEnd == 0 || r.adjacentUntil >= r.sweepEnd || s.remoteWindowSize.Load() == 0 {
		return 0, nil
	}
	var err error
	var next int64
	start := mathext.Max(r.adjacentUntil, r.acked+1)
	s.sendBuf.ascendFrom(start, func(seg *segment) bool {
		seq, _ := seg.Seq()
		if seq >= r.sweepEnd || !isDataProtocol(seg.Protocol()) {
			return false
		}
		if seg.txCount == 1 {
			if deadline := seg.txTime + seg.txTimeout.Microseconds(); deadline > now {
				next = deadline
				return false
			}
			if r.pace.tokens < 1 {
				next = now + 1000
				return false
			}
			s.preparePacketSegmentTx(seg, now)
			if err = s.output(seg, s.RemoteAddr()); err != nil {
				return false
			}
			retransmitBytes.Add(int64(len(seg.payload)))
			r.prr.charge()
			r.pace.tokens--
		}
		r.adjacentUntil = seq + 1
		return true
	})
	return next, err
}

func (s *Session) serverOutputLocked() (bool, error) {
	r := &s.recovery
	now := s.clock.Now().UnixMicro()
	rtt := s.rttStat.SmoothedRTT()
	if rtt <= 0 {
		rtt = 50 * time.Millisecond
	}
	cwnd := int(s.cubicSendAlgorithm.CongestionWindowSize())
	if r.sweepEnd > r.adjacentUntil {
		// Keep a bounded recovery train even if cumulative delivery was
		// stalled; the missing head temporarily blinds the ACK rate estimator.
		cwnd = mathext.Mid(minWindowSize, r.prr.flight/2, 128)
	}
	rate := r.pace.refill(now, cwnd, rtt, s.cubicSendAlgorithm.InSlowStart(), r.prr.hard && r.sweepEnd == 0)
	head := s.sendBuf.first()
	deadline := int64(0)
	if head != nil {
		// A delayed ACK for a duplicate from an earlier repair also points
		// at the current head. It is not evidence of a new loss before the
		// head could have made a round trip. An advancing ACK cancels this
		// pending repair. Leave a little slack for receiver ACK coalescing.
		repairAt := head.txTime
		if srtt := s.rttStat.SmoothedRTT(); srtt > 0 {
			repairAt += (srtt + 2*packetAckDelay).Microseconds()
		}
		expired := now >= head.txTime+head.txTimeout.Microseconds() && (r.probe != checkingProgress || now >= r.forwardDeadline)
		closeReq := head.Protocol() == closeSessionRequest
		if closeReq && expired && head.txCount >= closeRequestTxLimit {
			return true, nil
		}
		if expired || (r.repair && !closeReq && now >= repairAt) {
			if head.txCount >= txCountLimit || (head.txCount >= closeDataTxLimit && s.isCloseDrainStalled(now)) {
				return false, stderror.ErrTimeout
			}
			if closeReq {
				s.preparePacketSegmentTx(head, now)
			} else {
				s.beginRepair(now, head, rtt)
			}
			if err := s.output(head, s.RemoteAddr()); err != nil {
				return false, err
			}
			retransmitBytes.Add(int64(len(head.payload)))
			r.prr.charge()
			r.pace.tokens = mathext.Max(0., r.pace.tokens-1)
			if !closeReq {
				if err := s.repairAdjacent(now); err != nil {
					return false, err
				}
			}
		}
		deadline = head.txTime + head.txTimeout.Microseconds()
		if r.repair && !closeReq {
			deadline = mathext.Min(deadline, repairAt)
		}
		if r.probe == checkingProgress {
			// The new head predates the probe and its old deadline may already
			// have passed. Allow one RTT for the two forward probes to be ACKed.
			deadline = mathext.Max(deadline, r.forwardDeadline)
		}
		if r.due[0] != 0 && now >= r.due[0] {
			if r.pace.tokens >= 1 && s.remoteWindowSize.Load() > 0 {
				if err := s.output(head, s.RemoteAddr()); err != nil {
					return false, err
				}
				r.copies++
				artCopies.Add(1)
				r.prr.charge()
				r.pace.tokens--
				retransmitBytes.Add(int64(len(head.payload)))
				r.due[0] = r.due[1]
				r.due[1] = 0
			} else if s.remoteWindowSize.Load() == 0 {
				r.due = [2]int64{}
			} else {
				r.due[0] = now + int64(1/rate) + 1
			}
		}
		if r.due[0] != 0 {
			deadline = mathext.Min(deadline, r.due[0])
		}
	}
	if next, err := s.sweepExpired(now); err != nil {
		return false, err
	} else if next > 0 && (deadline == 0 || next < deadline) {
		deadline = next
	}
	// Snapshot credit once. sendBuf already counts each transmission; do not
	// also subtract the number of packets emitted in this pass.
	flight := s.sendBuf.Len()
	credit := cwnd - flight
	if r.prr.active() {
		credit = r.prr.allowance
	}
	credit = mathext.Min(credit, int(s.remoteWindowSize.Load())-flight)
	credit = mathext.Min(credit, s.sendBuf.Remaining()-1)
	for next := s.sendQueue.first(); next != nil; next = s.sendQueue.first() {
		closeReq := next.Protocol() == closeSessionRequest
		if closeReq {
			if s.sendBuf.Len() != 0 {
				break
			}
		} else {
			if credit <= 0 {
				break
			}
			if r.pace.tokens < 1 {
				// Refill at timer granularity, not with a syscall per datagram.
				when := now + mathext.Max(int64(200), int64((1-r.pace.tokens)/rate)+1)
				if deadline == 0 || when < deadline {
					deadline = when
				}
				pacedBursts.Add(1)
				break
			}
		}
		seg, _ := s.sendQueue.DeleteMin()
		if closeReq {
			s.closeRequestSent.Store(true)
		}
		s.preparePacketSegmentTx(seg, s.clock.Now().UnixMicro())
		if !s.sendBuf.Insert(seg) {
			return false, fmt.Errorf("server send buffer exhausted")
		}
		if err := s.output(seg, s.RemoteAddr()); err != nil {
			return false, err
		}
		if deadline == 0 {
			deadline = seg.txTime + seg.txTimeout.Microseconds()
		}
		if !closeReq {
			seq, _ := seg.Seq()
			r.highest = seq + 1
		}
		r.prr.charge()
		credit--
		r.pace.tokens--
	}
	s.nextRetransmissionTime.Store(deadline)
	return false, nil
}

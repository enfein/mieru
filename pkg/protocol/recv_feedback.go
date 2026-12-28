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
	"sync"

	"github.com/enfein/mieru/v3/pkg/metrics"
)

var (
	recvGapAck       = metrics.RegisterMetric("udp recovery", "ReceiveGapAckRequests", metrics.COUNTER)
	recvWindowUpdate = metrics.RegisterMetric("udp recovery", "ReceiveWindowUpdates", metrics.COUNTER)
	recvPressure     = metrics.RegisterMetric("udp recovery", "ReceivePressureAdvertisements", metrics.COUNTER)
)

type recvFeedback struct {
	// Only the input loop observes sequence numbers.
	high, tolerance, signals uint32
	gap                      bool
	// Serialize the queue snapshot with Read's window update decision.
	mu             sync.Mutex
	advertised     int
	sent, updating bool
}

// urgent requests at most one ACK per arrival. A short gap that closes
// before fast retransmit is evidence of reordering. Learn its depth, then
// gradually forget it as contiguous traffic arrives.
func (f *recvFeedback) urgent(seq, before, next uint32, inserted bool) bool {
	if !inserted {
		return false
	}
	if next != before {
		if f.gap {
			f.signals = 0
			if next > f.high {
				depth := f.high - before
				if depth <= 2 && depth > f.tolerance {
					f.tolerance = depth
				}
				f.gap = false
			}
			return true
		}
		if next%64 == 0 && f.tolerance > 0 {
			f.tolerance--
		}
		return false
	}
	if seq <= next || (f.gap && seq <= f.high) {
		return false
	}
	f.high, f.gap = seq, true
	depth := seq - next
	if depth <= f.tolerance || f.signals >= 3 {
		return false
	}
	f.signals++
	return true
}

func (s *Session) afterPacketReceive(seq, before uint32, inserted bool) {
	// Read can advance a delayed deadline concurrently with packet input.
	s.feedback.mu.Lock()
	defer s.feedback.mu.Unlock()
	if s.feedback.urgent(seq, before, s.nextRecv.Load(), inserted) {
		recvGapAck.Add(1)
		s.requestImmediateRecvAck()
	} else {
		s.requestPacketAck()
	}
}

func (s *Session) requestImmediateRecvAck() {
	now := s.clock.Now().UnixMicro()
	if s.ackOnDataRecv.Load() && s.ackDeadline.Load() <= now {
		return
	}
	s.ackDeadline.Store(now)
	s.ackOnDataRecv.Store(true)
	s.wakePacketOutput()
}

// Only an application backlog (not reordering) triggers pressure. Above
// half capacity, progressively discount free space as the reader falls behind.
func recvCredit(queued, buffered int) int {
	free := segmentTreeCapacity - queued - buffered
	if free <= 0 {
		return 0
	}
	const half = segmentTreeCapacity / 2
	if queued <= half {
		return free
	}
	return (free*(segmentTreeCapacity-queued) + half - 1) / half
}

func (s *Session) advertisedWindow() uint16 {
	f := &s.feedback
	f.mu.Lock()
	queued := s.recvQueue.Len()
	credit := recvCredit(queued, s.recvBuf.Len())
	f.advertised, f.sent, f.updating = credit, true, false
	f.mu.Unlock()
	if queued > segmentTreeCapacity/2 {
		recvPressure.Add(1)
	}
	return uint16(credit)
}

func (s *Session) afterPacketRead() {
	f := &s.feedback
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.sent || f.updating || f.advertised >= segmentTreeCapacity/2 {
		return
	}
	credit := recvCredit(s.recvQueue.Len(), s.recvBuf.Len())
	// Reopen immediately from zero, otherwise wait for meaningful growth.
	if credit <= f.advertised || (f.advertised != 0 && credit-f.advertised < minWindowSize) {
		return
	}
	f.updating = true
	recvWindowUpdate.Add(1)
	s.requestImmediateRecvAck()
}

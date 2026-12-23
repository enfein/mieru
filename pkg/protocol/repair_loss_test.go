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

	"github.com/enfein/mieru/v3/pkg/common"
)

// Drop the original head, its fast repair and the next timeout repair.
// Only the extra-copy budget differs between runs. Compare the next
// datagram actually received by the peer, not the planned ART offset.
func TestServerARTSecondRoundLoss(t *testing.T) {
	without := nextRepairDelay(t, false)
	with := nextRepairDelay(t, true)
	t.Logf("next repair after repeated loss: no credit %v, ART %v", without, with)
	if with <= 0 || with > 40*time.Millisecond || with >= without {
		t.Fatal("ART did not repair within one RTT before the next timeout")
	}
}

func nextRepairDelay(t *testing.T, allowReplica bool) time.Duration {
	t.Helper()
	s, read := recoveryFixture(t, 32)
	s.runOutputOncePacket()
	for i := 0; i < 16; i++ {
		read()
	}
	s.clock.Advance(40 * time.Millisecond)
	recoveryACK(s, 16)
	for s.sendQueue.Len() > 0 {
		s.clock.Advance(10 * time.Millisecond)
		s.runOutputOncePacket()
	}
	for i := 0; i < 16; i++ {
		read()
	}
	for i := 0; i < 3; i++ {
		recoveryACK(s, 16)
	}
	s.runOutputOncePacket()
	if s.recovery.repair {
		s.clock.Advance(45 * time.Millisecond)
		s.runOutputOncePacket()
	}
	if read() != 16 {
		t.Fatal("fast repair didn't target the missing head")
	}
	if !allowReplica {
		s.recovery.art.budget = 0
	}
	s.clock.Advance(s.sendBuf.first().txTimeout)
	s.runOutputOncePacket()
	if read() != 16 {
		t.Fatal("new round skipped the missing head")
	}
	delay := s.nextPacketOutputDelay()
	if !allowReplica && delay != s.sendBuf.first().txTimeout {
		t.Fatalf("without credit, next send in %v, want %v", delay, s.sendBuf.first().txTimeout)
	}
	s.clock.Advance(delay)
	s.runOutputOncePacket()
	if read() != 16 {
		t.Fatal("replica changed sequence number")
	}
	recoveryACK(s, 32)
	s.runOutputOncePacket()
	if s.sendBuf.Len() != 0 || s.recovery.due[0] != 0 {
		t.Fatal("ACK did not stop retransmission")
	}
	return delay
}

func TestServerARTConsecutiveHoles(t *testing.T) {
	s, read := recoveryFixture(t, 16)
	s.runOutputOncePacket()
	for i := 0; i < 16; i++ {
		read()
	}
	s.clock.Advance(50 * time.Millisecond)
	for i := 0; i < 3; i++ {
		recoveryACK(s, 0)
	}
	s.runOutputOncePacket()
	if read() != 0 {
		t.Fatal("failed to repair head")
	}
	s.clock.Advance(50 * time.Millisecond)
	recoveryACK(s, 1)
	s.runOutputOncePacket()
	for _, seq := range []uint32{1, 2, 3} {
		if got := read(); got != seq {
			t.Fatalf("burst repair seq=%d, want %d", got, seq)
		}
	}
	recoveryACK(s, 2)
	s.runOutputOncePacket()
	if s.sendBuf.first().txCount != 2 {
		t.Fatal("already repaired neighbor sent twice")
	}
	recoveryACK(s, 16)
	if s.sendBuf.Len() != 0 {
		t.Fatal("burst not retired")
	}
}

func TestServerRecoveryStartupBounded(t *testing.T) {
	s, read := recoveryFixture(t, 12)
	s.runOutputOncePacket()
	for i := 0; i < 12; i++ {
		read()
	}
	s.clock.Advance(40 * time.Millisecond)
	recoveryACK(s, 5)
	for i := 0; i < 3; i++ {
		recoveryACK(s, 5)
	}
	s.runOutputOncePacket()
	s.clock.Advance(2 * time.Millisecond)
	s.runOutputOncePacket()
	if read() != 5 {
		t.Fatal("missing fast repair")
	}
	reduced := s.cubicSendAlgorithm.CongestionWindowSize()
	recoveryACK(s, 12)
	if !s.cubicSendAlgorithm.InSlowStart() || s.cubicSendAlgorithm.CongestionWindowSize() != reduced {
		t.Fatal("recovery must retain reduced window")
	}
	for i := uint32(12); i < 16; i++ {
		s.sendQueue.Insert(testServerDataSegment(i, []byte{1}))
	}
	s.clock.Advance(40 * time.Millisecond)
	s.runOutputOncePacket()
	for i := 0; i < 4; i++ {
		read()
	}
	for i := 0; i < 3; i++ {
		recoveryACK(s, 12)
	}
	s.runOutputOncePacket()
	s.clock.Advance(45 * time.Millisecond)
	s.runOutputOncePacket()
	read()
	recoveryACK(s, 16)
	if s.cubicSendAlgorithm.InSlowStart() {
		t.Fatal("repeated loss must disable startup probing")
	}
}

func TestServerRecoveryDeepBurst(t *testing.T) {
	s, read := recoveryFixture(t, 16)
	s.runOutputOncePacket()
	for i := 0; i < 16; i++ {
		read()
	}
	s.clock.Advance(3 * time.Second)
	r := &s.recovery
	r.prr = recoveryWindow{end: 16, flight: 16, hard: true}
	r.sweepEnd = 16
	r.adjacentUntil = 1
	r.pace.tokens = 3
	now := s.clock.Now().UnixMicro()
	deadline, err := s.sweepExpired(now)
	if err != nil || deadline <= now || r.adjacentUntil != 4 {
		t.Fatalf("sweep failed to pace: %d, %d, %v", deadline, r.adjacentUntil, err)
	}
	for _, seq := range []uint32{1, 2, 3} {
		if read() != seq {
			t.Fatal("wrong repair sequence")
		}
	}
	recoveryACK(s, 10)
	r.pace.tokens = 2
	if _, err = s.sweepExpired(now + 1000); err != nil {
		t.Fatal(err)
	}
	if read() != 11 || read() != 12 {
		t.Fatal("sweep repeated acknowledged packets or the head")
	}
}

func TestServerRecoveryStaleDuplicate(t *testing.T) {
	s, read := recoveryFixture(t, 3)
	s.rttStat.UpdateRTT(60 * time.Millisecond)
	s.runOutputOncePacket()
	read()
	read()
	read()
	s.clock.Advance(time.Millisecond)
	for i := 0; i < 3; i++ {
		recoveryACK(s, 0)
	}
	s.runOutputOncePacket()
	if s.sendBuf.first().txCount != 1 || s.recovery.prr.active() {
		t.Fatal("duplicate ACKs caused loss before a first RTT")
	}
	recoveryACK(s, 3)
	s.clock.Advance(80 * time.Millisecond)
	s.runOutputOncePacket()
	if s.recovery.repair || s.recovery.prr.active() {
		t.Fatal("ACK did not cancel deferred recovery")
	}
}

func TestServerFeedbackWindowReopen(t *testing.T) {
	s, _, _ := newTestPacketSession(t)
	s.isClient = false
	for i := uint32(0); i < segmentTreeCapacity; i++ {
		s.recvQueue.Insert(testDataSegment(1, i, []byte{1}, common.PacketTransport))
	}
	if s.outgoingWindow() != 0 {
		t.Fatal("full receive window advertised credit")
	}
	if _, err := s.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if !s.ackOnDataRecv.Load() || s.ackDeadline.Load() > s.clock.Now().UnixMicro() || s.outgoingWindow() != 1 {
		t.Fatal("reading a byte did not reopen the window immediately")
	}
}

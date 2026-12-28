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

// Exercise the real packet writer and decode the peer-visible sequence space.
func recoveryFixture(t *testing.T, count uint32) (*Session, func() uint32) {
	t.Helper()
	s, conn, block := newTestPacketSession(t)
	s.isClient = false
	u := s.conn.(*PacketUnderlay)
	u.isClient = false
	s.block.Store(&u.block)
	u.sessionMap.Store(s.id, s)
	s.clock.SetTime(time.Unix(200, 0))
	s.lastTXTime.Store(s.clock.Now().UnixMicro())
	s.heartbeatJitter = 0
	s.remoteWindowSize.Store(4096)
	for i := uint32(0); i < count; i++ {
		s.sendQueue.Insert(testServerDataSegment(i, []byte{byte(i)}))
	}
	s.nextSend.Store(count)
	return s, func() uint32 {
		t.Helper()
		return decodePacketMetadataForTest(t, block, readPacketForTest(t, conn)).(*dataAckStruct).seq
	}
}

func recoveryACK(s *Session, seq uint32) {
	s.serverAck(&dataAckStruct{baseStruct: baseStruct{protocol: uint8(ackClientToServer)}, unAckSeq: seq, windowSize: 4096})
}

func TestServerFlightCreditAndCumulativeRTT(t *testing.T) {
	s, read := recoveryFixture(t, 17)
	s.runOutputOncePacket()
	for i := uint32(0); i < 16; i++ {
		if got := read(); got != i {
			t.Fatalf("packet %d arrived as %d", i, got)
		}
	}
	if s.sendBuf.Len() != 16 || s.sendQueue.Len() != 1 {
		t.Fatal("not exactly one initial congestion window on wire")
	}
	s.clock.Advance(40 * time.Millisecond)
	recoveryACK(s, 16)
	if got := s.rttStat.MeanDeviation(); got != 20*time.Millisecond {
		t.Fatalf("cumulative ACK was sampled more than once: deviation %v", got)
	}
	s.runOutputOncePacket()
	if read() != 16 {
		t.Fatal("lost unsent data")
	}
	recoveryACK(s, 1000)
	if s.sendBuf.Len() != 1 {
		t.Fatal("future ACK freed undelivered segment")
	}
}

func TestServerARTRepairAndCancellation(t *testing.T) {
	s, read := recoveryFixture(t, 5)
	s.runOutputOncePacket()
	for i := 0; i < 5; i++ {
		read()
	}
	s.clock.Advance(50 * time.Millisecond)
	recoveryACK(s, 1)
	r := &s.recovery
	r.art.credit(1000)
	r.art.observe(true, 1)
	for i := 0; i < 3; i++ {
		recoveryACK(s, 1)
	}
	s.runOutputOncePacket()
	if r.due[0] == 0 && r.repair {
		s.clock.Advance(2 * time.Millisecond)
		s.runOutputOncePacket()
	}
	if read() != 1 || r.due[0] == 0 {
		t.Fatal("loss did not schedule separated copies of first hole")
	}
	s.clock.Advance(time.Duration(r.due[0]-s.clock.Now().UnixMicro()) * time.Microsecond)
	s.runOutputOncePacket()
	if read() != 1 || s.sendBuf.first().txCount != 2 {
		t.Fatal("replica changed seq or counted as a second RTO round")
	}
	recoveryACK(s, 3)
	if r.due[0] != 0 {
		t.Fatal("repair survived cumulative ACK")
	}
	s.runOutputOncePacket()
	if read() != 3 {
		t.Fatal("partial ACK did not repair second hole")
	}
	recoveryACK(s, 5)
	s.clock.Advance(time.Second)
	s.runOutputOncePacket()
	if s.sendBuf.Len() != 0 || r.prr.active() || r.copies != 0 || r.due[0] != 0 {
		t.Fatal("completed transfer retained repair state")
	}
}

func TestServerProbeDetectsLateFlight(t *testing.T) {
	s, read := recoveryFixture(t, 24)
	s.runOutputOncePacket()
	for i := 0; i < 16; i++ {
		read()
	}
	s.clock.Advance(s.sendBuf.first().txTimeout)
	s.runOutputOncePacket()
	if read() != 0 || s.recovery.probe != awaitingProgress {
		t.Fatal("timeout did not probe oldest alone")
	}
	recoveryACK(s, 2)
	s.runOutputOncePacket()
	if read() != 16 || read() != 17 || s.sendBuf.Len() != 16 {
		t.Fatal("expected only two forward probes")
	}
	recoveryACK(s, 4)
	if s.recovery.prr.active() {
		t.Fatal("further ACK progress did not release F-RTO")
	}
}

func TestServerDropsOutOfOrderOnlyAtReservedSlot(t *testing.T) {
	s := NewSession(1, false, 1400, nil, nil)
	s.transportProtocol = common.PacketTransport
	for i := uint32(1); i < segmentTreeCapacity; i++ {
		s.recvBuf.Insert(testDataSegment(1, i, []byte{1}, common.PacketTransport))
	}
	if err := s.inputData(testDataSegment(1, segmentTreeCapacity, []byte{2}, common.PacketTransport)); err != nil {
		t.Fatal(err)
	}
	if s.receiveWindowSize() != 1 {
		t.Fatal("reserved slot stolen by out-of-order segment")
	}
	if err := s.inputData(testDataSegment(1, 0, []byte{0}, common.PacketTransport)); err != nil {
		t.Fatal(err)
	}
	if s.nextRecv.Load() != segmentTreeCapacity || s.recvQueue.Len() != segmentTreeCapacity {
		t.Fatal("missing head could not unlock entire queue")
	}
}

func TestServerRecoveryEpoch(t *testing.T) {
	w := recoveryWindow{flight: 100, target: 70}
	w.charge()
	w.onACK(10, 90)
	if w.allowance != 6 {
		t.Fatalf("PRR allowed %d segments, want 6", w.allowance)
	}
	w.onACK(0, 90)
	w.onACK(0, 90)
	w.onACK(3, 87)
	if w.delivered != 13 {
		t.Fatalf("double counted dupACKs: %d", w.delivered)
	}
}

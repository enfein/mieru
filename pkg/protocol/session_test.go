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
	"bytes"
	"context"
	"errors"
	"io"
	mrand "math/rand"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/cipher"
	"github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/stderror"
	"google.golang.org/protobuf/proto"
)

// ---------- PUBLIC METHODS ----------

func TestSessionReadDrainsQueuedDataOnConcurrentClose(t *testing.T) {
	tests := []struct {
		name    string
		deliver func(t *testing.T, s *Session)
		want    string
		wantErr error
	}{
		{
			name: "graceful finalize right after queueing data",
			deliver: func(t *testing.T, s *Session) {
				if err := s.input(testServerDataSegment(0, []byte("tail-payload"))); err != nil {
					t.Errorf("input(seq 0) failed: %v", err)
					return
				}
				closeReq := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				closeReq.metadata.(*sessionStruct).seq = 1
				if err := s.input(closeReq); err != nil {
					t.Errorf("input(closeSessionRequest) failed: %v", err)
				}
			},
			want:    "tail-payload",
			wantErr: io.EOF,
		},
		{
			name: "reordered close finishes inside inputData when gap closes",
			deliver: func(t *testing.T, s *Session) {
				closeReq := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				closeReq.metadata.(*sessionStruct).seq = 1
				if err := s.input(closeReq); err != nil {
					t.Errorf("input(closeSessionRequest) failed: %v", err)
					return
				}
				if err := s.input(testServerDataSegment(0, []byte("tail-payload"))); err != nil {
					t.Errorf("input(seq 0) failed: %v", err)
				}
			},
			want:    "tail-payload",
			wantErr: io.EOF,
		},
		{
			name: "truncated close after grace period still drains queued prefix",
			deliver: func(t *testing.T, s *Session) {
				if err := s.input(testServerDataSegment(0, []byte("prefix"))); err != nil {
					t.Errorf("input(seq 0) failed: %v", err)
					return
				}
				closeReq := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				closeReq.metadata.(*sessionStruct).seq = 2
				if err := s.input(closeReq); err != nil {
					t.Errorf("input(closeSessionRequest) failed: %v", err)
					return
				}
				s.clock.Advance(s.remoteCloseGracePeriod())
				s.runOutputOncePacket()
			},
			want:    "prefix",
			wantErr: io.ErrUnexpectedEOF,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for iter := 0; iter < 50; iter++ {
				s, _, _ := newTestPacketSession(t)
				s.clock.SetTime(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
				s.lastTXTime.Store(s.clock.Now().UnixMicro())
				s.heartbeatJitter = 0

				type readOutcome struct {
					got string
					err error
				}
				done := make(chan readOutcome, 1)
				started := make(chan struct{})
				go func() {
					close(started)
					var out bytes.Buffer
					buf := make([]byte, 8)
					for {
						n, err := s.Read(buf)
						out.Write(buf[:n])
						if err != nil {
							done <- readOutcome{got: out.String(), err: err}
							return
						}
					}
				}()

				<-started
				// Let Read() enter its select wait before queueing data and closing channels.
				time.Sleep(time.Millisecond)
				test.deliver(t, s)

				res := <-done
				if !errors.Is(res.err, test.wantErr) {
					t.Fatalf("iter %d Read() error = %v, want %v", iter, res.err, test.wantErr)
				}
				if res.got != test.want {
					t.Fatalf("iter %d Read() payload = %q, want %q", iter, res.got, test.want)
				}
			}
		})
	}
}

func TestFirstPacketWritePiggyback(t *testing.T) {
	payload := []byte("first packet write")
	s := NewSession(1, true, 1400, nil, nil)
	s.transportProtocol = common.PacketTransport
	s.forwardStateTo(sessionAttached)
	segments, n, err := collectSessionSegments(t, s, 1, func() (int, error) {
		return s.Write(payload)
	})
	if err != nil || n != len(payload) {
		t.Fatalf("Write() = (%d, %v), want (%d, nil)", n, err, len(payload))
	}
	ss := segments[0].metadata.(*sessionStruct)
	if ss.Protocol() != openSessionRequest || ss.payloadLen != uint16(len(payload)) || !bytes.Equal(segments[0].payload, payload) {
		t.Fatalf("openSessionRequest segment = %v, want piggyback payload", segments[0])
	}
}

func TestLowEntropyFirstPacketNoPiggyback(t *testing.T) {
	payload := []byte("low entropy first packet write")
	s := NewSession(1, true, 1400, nil, testLowEntropyTrafficPattern(appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_32, appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_ROTATE_LEFT_3))
	s.transportProtocol = common.PacketTransport
	s.forwardStateTo(sessionAttached)
	segments, n, err := collectSessionSegments(t, s, 2, func() (int, error) {
		return s.Write(payload)
	})
	if err != nil || n != len(payload) {
		t.Fatalf("Write() = (%d, %v), want (%d, nil)", n, err, len(payload))
	}
	ss := segments[0].metadata.(*sessionStruct)
	if ss.Protocol() != openSessionRequest || ss.payloadLen != 0 || len(segments[0].payload) != 0 {
		t.Fatalf("openSessionRequest segment = %v, want empty payload", segments[0])
	}
	if das := segments[1].metadata.(*dataAckStruct); das.Protocol() != dataClientToServerLowEntropy || !bytes.Equal(segments[1].payload, payload) {
		t.Fatalf("data segment = %v, want low entropy metadata and original payload", segments[1])
	}
}

// TestServerSessionWriteRightAfterAccept writes on server sessions as soon as
// Accept returns them, while their input loops may still be handling the open
// session request. Run with -race: the per user metrics a server session
// registers in its input loop are read by Read and Write.
func TestServerSessionWriteRightAfterAccept(t *testing.T) {
	port, err := common.UnusedUDPPort()
	if err != nil {
		t.Fatalf("common.UnusedUDPPort() failed: %v", err)
	}
	address := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port}
	server := NewMux(false).SetServerUsers(users).
		SetEndpoints([]UnderlayProperties{NewUnderlayProperties(1400, common.PacketTransport, address, nil)})
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start() failed: %v", err)
	}
	defer server.Close()
	client := NewMux(true).
		SetClientUserNamePassword("xiaochitang", cipher.HashPassword([]byte("kuiranbudong"), []byte("xiaochitang"))).
		SetClientMultiplexFactor(0).
		SetEndpoints([]UnderlayProperties{NewUnderlayProperties(1400, common.PacketTransport, nil, address)})
	defer client.Close()
	for i := 0; i < 20; i++ {
		conn, err := client.DialContext(context.Background())
		if err != nil {
			t.Fatalf("DialContext() failed: %v", err)
		}
		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatalf("client Write() failed: %v", err)
		}
		accepted, err := server.Accept()
		if err != nil {
			t.Fatalf("Accept() failed: %v", err)
		}
		if _, err := accepted.Write([]byte("pong")); err != nil {
			t.Fatalf("server Write() failed: %v", err)
		}
		reply := make([]byte, 4)
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.ReadFull(conn, reply); err != nil || string(reply) != "pong" {
			t.Fatalf("client read %q, %v", reply, err)
		}
		accepted.Close()
		conn.Close()
	}
}

// ---------- STATE CHANGE ----------

func TestClientStreamSessionOpen(t *testing.T) {
	tests := []struct {
		name      string
		seg       *segment
		wantState sessionState
	}{
		{
			name:      "open_session_response",
			seg:       testSessionSegment(openSessionResponse, 1, common.StreamTransport),
			wantState: sessionEstablished,
		},
		{
			name: "server_data",
			seg: func() *segment {
				seg := testDataSegment(1, 0, []byte("payload"), common.StreamTransport)
				seg.metadata.(*dataAckStruct).protocol = uint8(dataServerToClient)
				return seg
			}(),
			wantState: sessionEstablished,
		},
		{
			name: "server_low_entropy_data",
			seg: func() *segment {
				seg := testDataSegment(1, 0, []byte("payload"), common.StreamTransport)
				seg.metadata.(*dataAckStruct).protocol = uint8(dataServerToClientLowEntropy)
				return seg
			}(),
			wantState: sessionEstablished,
		},
		{
			name: "server_ack",
			seg: func() *segment {
				seg := testDataSegment(1, 0, nil, common.StreamTransport)
				seg.metadata.(*dataAckStruct).protocol = uint8(ackServerToClient)
				return seg
			}(),
			wantState: sessionAttached,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSession(1, true, 1400, nil, nil)
			s.transportProtocol = common.StreamTransport
			s.forwardStateTo(sessionAttached)
			if err := s.input(tc.seg); err != nil {
				t.Fatalf("input() failed: %v", err)
			}
			if got := sessionState(s.state.Load()); got != tc.wantState {
				t.Errorf("session state = %v, want %v", got, tc.wantState)
			}
		})
	}
}

func TestClientPacketSessionOpen(t *testing.T) {
	tests := []struct {
		name      string
		seg       *segment
		wantState sessionState
	}{
		{
			name:      "open_session_response",
			seg:       testSessionSegment(openSessionResponse, 1, common.PacketTransport),
			wantState: sessionEstablished,
		},
		{
			name:      "server_data",
			seg:       testServerDataSegment(0, []byte("payload")),
			wantState: sessionEstablished,
		},
		{
			name: "server_low_entropy_data",
			seg: func() *segment {
				seg := testServerDataSegment(0, []byte("payload"))
				seg.metadata.(*dataAckStruct).protocol = uint8(dataServerToClientLowEntropy)
				return seg
			}(),
			wantState: sessionEstablished,
		},
		{
			name: "server_ack",
			seg: func() *segment {
				seg := testServerDataSegment(0, nil)
				seg.metadata.(*dataAckStruct).protocol = uint8(ackServerToClient)
				return seg
			}(),
			wantState: sessionAttached,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestOpeningPacketSession(t)
			if !s.isClientPacketSessionOpening() {
				t.Fatalf("the session is not opening")
			}
			if err := s.input(tc.seg); err != nil {
				t.Fatalf("input() failed: %v", err)
			}
			if got := sessionState(s.state.Load()); got != tc.wantState {
				t.Errorf("session state = %v, want %v", got, tc.wantState)
			}
		})
	}
}

// ---------- INPUT ----------

func TestPacketLowEntropyDuplicateAndReordering(t *testing.T) {
	s := NewSession(1, true, 1400, nil, nil)
	s.transportProtocol = common.PacketTransport
	newSegment := func(seq uint32, payload string) *segment {
		return &segment{
			metadata: &dataAckStruct{
				baseStruct: baseStruct{protocol: uint8(dataServerToClientLowEntropy)},
				sessionID:  1,
				seq:        seq,
				windowSize: segmentTreeCapacity,
				payloadLen: uint16(len(payload)),
				fragment:   0,
			},
			payload:   []byte(payload),
			transport: common.PacketTransport,
		}
	}
	if err := s.input(newSegment(1, "second")); err != nil {
		t.Fatalf("input(out of order) failed: %v", err)
	}
	if err := s.input(newSegment(1, "second")); err != nil {
		t.Fatalf("input(duplicate) failed: %v", err)
	}
	if got := s.recvQueue.Len(); got != 0 {
		t.Fatalf("recvQueue length before gap closes = %d, want 0", got)
	}
	if err := s.input(newSegment(0, "first")); err != nil {
		t.Fatalf("input(first) failed: %v", err)
	}

	// Received segments should be in order and have no duplicates.
	for i, want := range []string{"first", "second"} {
		got, ok := s.recvQueue.DeleteMin()
		if !ok {
			t.Fatalf("recvQueue item %d is missing", i)
		}
		if string(got.payload) != want {
			t.Errorf("recvQueue item %d = %q, want %q", i, got.payload, want)
		}
	}
	if got := s.recvBuf.Len(); got != 0 {
		t.Errorf("recvBuf length = %d, want 0", got)
	}
}

// ---------- OUTPUT ----------

// TestStreamLowEntropyWriteChunk verifies framing metadata, fragmentation,
// and plaintext preservation for all low-entropy modes.
func TestStreamLowEntropyWriteChunk(t *testing.T) {
	tests := []struct {
		mode              appctlpb.LowEntropyMode
		rotation          appctlpb.LowEntropyMaskRotation
		wantFragments     int
		wantFirstPartLen  int
		wantSecondPartLen int
	}{
		{appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_32, appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_NO_ROTATION, 2, 32764, 4},
		{appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_40, appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_ROTATE_RIGHT_7, 1, maxPDU, 0},
		{appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_48, appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_ROTATE_LEFT_3, 1, maxPDU, 0},
		{appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_56, appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_ROTATE_RIGHT_15, 1, maxPDU, 0},
	}
	payload := make([]byte, maxPDU)
	for i := range payload {
		payload[i] = byte(i)
	}
	for _, test := range tests {
		t.Run(test.mode.String(), func(t *testing.T) {
			s := NewSession(1, true, 1400, nil, testLowEntropyTrafficPattern(test.mode, test.rotation))
			s.transportProtocol = common.StreamTransport
			segments, n, err := collectSessionSegments(t, s, test.wantFragments, func() (int, error) {
				return s.writeChunk(payload)
			})
			if err != nil || n != len(payload) {
				t.Fatalf("writeChunk() = (%d, %v), want (%d, nil)", n, err, len(payload))
			}
			var reconstructed []byte
			for i, seg := range segments {
				das := seg.metadata.(*dataAckStruct)
				if das.Protocol() != dataClientToServerLowEntropy {
					t.Errorf("fragment %d protocol = %v, want %v", i, das.Protocol(), dataClientToServerLowEntropy)
				}
				if das.lowEntropyMode != uint8(test.mode) || das.lowEntropyMaskRotation != uint8(test.rotation) {
					t.Errorf("fragment %d low entropy config = (%d, %d), want (%d, %d)", i, das.lowEntropyMode, das.lowEntropyMaskRotation, test.mode, test.rotation)
				}
				if das.extractedPayloadLen != uint16(len(seg.payload)) {
					t.Errorf("fragment %d extracted length = %d, want %d", i, das.extractedPayloadLen, len(seg.payload))
				}
				wantEncodedLen, err := lowEntropyEncodedPayloadLen(len(seg.payload), test.mode)
				if err != nil {
					t.Fatalf("lowEntropyEncodedPayloadLen() failed: %v", err)
				}
				if das.payloadLen != wantEncodedLen || das.lowEntropyMask != 0 {
					t.Errorf("fragment %d metadata = %v, want encoded length %d and deferred mask", i, das, wantEncodedLen)
				}
				reconstructed = append(reconstructed, seg.payload...)
			}
			if len(segments[0].payload) != test.wantFirstPartLen {
				t.Errorf("first fragment length = %d, want %d", len(segments[0].payload), test.wantFirstPartLen)
			}
			if test.wantSecondPartLen > 0 && len(segments[1].payload) != test.wantSecondPartLen {
				t.Errorf("second fragment length = %d, want %d", len(segments[1].payload), test.wantSecondPartLen)
			}
			if !bytes.Equal(reconstructed, payload) {
				t.Fatal("fragment payloads don't reconstruct the original plaintext")
			}
		})
	}
}

// TestPacketLowEntropyWriteChunk verifies framing metadata, MTU-bounded
// fragmentation, and plaintext preservation for all low-entropy modes.
func TestPacketLowEntropyWriteChunk(t *testing.T) {
	tests := []struct {
		mode     appctlpb.LowEntropyMode
		rotation appctlpb.LowEntropyMaskRotation
	}{
		{appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_32, appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_NO_ROTATION},
		{appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_40, appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_ROTATE_RIGHT_7},
		{appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_48, appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_ROTATE_LEFT_3},
		{appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_56, appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_ROTATE_RIGHT_15},
	}
	payload := make([]byte, maxPDU)
	for i := range payload {
		payload[i] = byte(i)
	}
	for _, test := range tests {
		t.Run(test.mode.String(), func(t *testing.T) {
			s := NewSession(1, true, 1400, nil, testLowEntropyTrafficPattern(test.mode, test.rotation))
			s.transportProtocol = common.PacketTransport
			fragmentSize, err := maxFragmentSize(s.mtu, s.transportProtocol, test.mode)
			if err != nil {
				t.Fatalf("maxFragmentSize() failed: %v", err)
			}
			wantFragments := (len(payload)-1)/fragmentSize + 1
			segments, n, err := collectSessionSegments(t, s, wantFragments, func() (int, error) {
				return s.writeChunk(payload)
			})
			if err != nil || n != len(payload) {
				t.Fatalf("writeChunk() = (%d, %v), want (%d, nil)", n, err, len(payload))
			}
			var reconstructed []byte
			for i, seg := range segments {
				das := seg.metadata.(*dataAckStruct)
				if das.Protocol() != dataClientToServerLowEntropy {
					t.Errorf("fragment %d protocol = %v, want %v", i, das.Protocol(), dataClientToServerLowEntropy)
				}
				if das.lowEntropyMode != uint8(test.mode) || das.lowEntropyMaskRotation != uint8(test.rotation) {
					t.Errorf("fragment %d low entropy config = (%d, %d), want (%d, %d)", i, das.lowEntropyMode, das.lowEntropyMaskRotation, test.mode, test.rotation)
				}
				if len(seg.payload) > fragmentSize || das.extractedPayloadLen != uint16(len(seg.payload)) {
					t.Errorf("fragment %d plaintext length = %d, limit %d, extracted length %d", i, len(seg.payload), fragmentSize, das.extractedPayloadLen)
				}
				wantEncodedLen, err := lowEntropyEncodedPayloadLen(len(seg.payload), test.mode)
				if err != nil {
					t.Fatalf("lowEntropyEncodedPayloadLen() failed: %v", err)
				}
				if das.payloadLen != wantEncodedLen || int(das.payloadLen)+packetOverhead > s.mtu {
					t.Errorf("fragment %d encoded length = %d, want %d within MTU %d", i, das.payloadLen, wantEncodedLen, s.mtu)
				}
				reconstructed = append(reconstructed, seg.payload...)
			}
			if !bytes.Equal(reconstructed, payload) {
				t.Fatal("fragment payloads don't reconstruct the original plaintext")
			}
		})
	}
}

func TestPacketRetransmissionDeadline(t *testing.T) {
	s, receiverConn, _ := newTestPacketSession(t)
	s.clock.SetTime(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
	s.lastTXTime.Store(s.clock.Now().UnixMicro())
	s.heartbeatJitter = 0

	// Sending into an empty sendBuf overwrites any stale timestamp with the segment deadline.
	s.nextRetransmissionTime.Store(0)
	seg := testDataSegment(1, 0, []byte("first"), common.PacketTransport)
	if !s.sendQueue.Insert(seg) {
		t.Fatal("failed to queue segment")
	}
	s.runOutputOncePacket()
	readPacketForTest(t, receiverConn)
	if s.sendBuf.Len() != 1 {
		t.Fatalf("sendBuf length = %d, want 1", s.sendBuf.Len())
	}
	if got, want := seg.txTime, s.clock.Now().UnixMicro(); got != want {
		t.Fatalf("first transmission time = %d, want %d", got, want)
	}
	if got, want := s.nextRetransmissionTime.Load(), seg.txTime+seg.txTimeout.Microseconds(); got != want {
		t.Fatalf("nextRetransmissionTime after first send = %d, want %d", got, want)
	}

	// Output checks before the segment's deadline must not retransmit.
	s.clock.Advance(seg.txTimeout - time.Microsecond)
	s.runOutputOncePacket()
	if seg.txCount != 1 {
		t.Fatalf("txCount before deadline = %d, want 1", seg.txCount)
	}
	if got, want := s.nextRetransmissionTime.Load(), seg.txTime+seg.txTimeout.Microseconds(); got != want {
		t.Fatalf("nextRetransmissionTime before deadline = %d, want %d", got, want)
	}

	// At the deadline, retransmission schedules the next check in the future.
	s.clock.Advance(time.Microsecond)
	s.runOutputOncePacket()
	readPacketForTest(t, receiverConn)
	if seg.txCount != 2 {
		t.Fatalf("txCount = %d, want 2", seg.txCount)
	}
	if got, want := seg.txTime, s.clock.Now().UnixMicro(); got != want {
		t.Fatalf("retransmission time = %d, want %d", got, want)
	}
	if got, want := s.nextRetransmissionTime.Load(), seg.txTime+seg.txTimeout.Microseconds(); got != want {
		t.Fatalf("nextRetransmissionTime after retransmission = %d, want %d", got, want)
	}
	if s.nextRetransmissionTime.Load() <= s.clock.Now().UnixMicro() {
		t.Fatal("nextRetransmissionTime after retransmission is not in the future")
	}

	// A far away deadline from a backed off segment doesn't delay the
	// check of a newly sent segment.
	far := s.clock.Now().Add(maxBackOffDuration).UnixMicro()
	s.nextRetransmissionTime.Store(far)
	second := testDataSegment(1, 1, []byte("second"), common.PacketTransport)
	if !s.sendQueue.Insert(second) {
		t.Fatal("failed to queue second segment")
	}
	s.runOutputOncePacket()
	readPacketForTest(t, receiverConn)
	if s.sendBuf.Len() != 2 {
		t.Fatalf("sendBuf length = %d, want 2", s.sendBuf.Len())
	}
	if got, want := s.nextRetransmissionTime.Load(), second.txTime+second.txTimeout.Microseconds(); got != want {
		t.Fatalf("nextRetransmissionTime after second send = %d, want %d", got, want)
	}
}

func TestPacketTxTimeoutBackoff(t *testing.T) {
	s := NewSession(1, true, 1400, nil, nil)
	s.rttStat.UpdateRTT(200 * time.Millisecond)
	wantBaseRTO := 200*time.Millisecond + 4*100*time.Millisecond + packetAckDelay
	if got := s.rttStat.RTO(); got != wantBaseRTO {
		t.Fatalf("base RTO = %v, want %v", got, wantBaseRTO)
	}

	tests := []struct {
		name    string
		rto     time.Duration
		txCount byte
		want    time.Duration
	}{
		{name: "first transmission uses 1x RTO", rto: 400 * time.Millisecond, txCount: 1, want: 400 * time.Millisecond},
		{name: "first retry uses 1.5x RTO", rto: 400 * time.Millisecond, txCount: 2, want: 600 * time.Millisecond},
		{name: "second retry preserves fractional 2.25x RTO", rto: 400 * time.Millisecond, txCount: 3, want: 900 * time.Millisecond},
		{name: "third retry preserves fractional 3.375x RTO", rto: 400 * time.Millisecond, txCount: 4, want: 1350 * time.Millisecond},
		{name: "capped at maxBackOffDuration", rto: 2 * time.Second, txCount: 4, want: maxBackOffDuration},
		{name: "large txCount does not overflow", rto: 2 * time.Second, txCount: 200, want: maxBackOffDuration},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := packetTxTimeout(test.rto, test.txCount); got != test.want {
				t.Fatalf("packetTxTimeout(%v, %d) = %v, want %v", test.rto, test.txCount, got, test.want)
			}
		})
	}
}

func TestPacketOutputDelay(t *testing.T) {
	tests := []struct {
		name  string
		setup func(s *Session)
		want  time.Duration
	}{
		{
			name:  "idle waits for heartbeat",
			setup: func(s *Session) {},
			want:  sessionHeartbeatInterval,
		},
		{
			name: "heartbeat includes jitter",
			setup: func(s *Session) {
				s.heartbeatJitter = 250 * time.Millisecond
				s.clock.Advance(time.Second)
			},
			want: sessionHeartbeatInterval + 250*time.Millisecond - time.Second,
		},
		{
			name:  "pending ack",
			setup: func(s *Session) { s.requestPacketAck() },
			want:  packetAckDelay,
		},
		{
			name: "pending retransmission",
			setup: func(s *Session) {
				s.sendBuf.Insert(testDataSegment(1, 0, []byte("a"), common.PacketTransport))
				s.nextRetransmissionTime.Store(s.clock.Now().Add(50 * time.Millisecond).UnixMicro())
			},
			want: 50 * time.Millisecond,
		},
		{
			name: "overdue retransmission",
			setup: func(s *Session) {
				s.sendBuf.Insert(testDataSegment(1, 0, []byte("a"), common.PacketTransport))
				s.nextRetransmissionTime.Store(0)
			},
			want: minOutputInterval,
		},
		{
			name: "stale retransmission time is ignored when sendBuf is empty",
			setup: func(s *Session) {
				s.nextRetransmissionTime.Store(0)
			},
			want: sessionHeartbeatInterval,
		},
		{
			name: "opening client ignores ack and heartbeat",
			setup: func(s *Session) {
				s.state.Store(int32(sessionAttached))
				s.requestPacketAck()
				s.lastTXTime.Store(0)
			},
			want: sessionHeartbeatInterval,
		},
		{
			name: "opening client retransmits open request",
			setup: func(s *Session) {
				s.state.Store(int32(sessionAttached))
				s.sendBuf.Insert(testSessionSegment(openSessionRequest, 1, common.PacketTransport))
				s.nextRetransmissionTime.Store(s.clock.Now().Add(20 * time.Millisecond).UnixMicro())
			},
			want: 20 * time.Millisecond,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := NewSession(1, true, 1400, nil, nil)
			s.clock.SetTime(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
			s.lastTXTime.Store(s.clock.Now().UnixMicro())
			s.heartbeatJitter = 0
			s.transportProtocol = common.PacketTransport
			s.forwardStateTo(sessionEstablished)
			test.setup(s)
			got := s.nextPacketOutputDelay()
			if got != test.want {
				t.Fatalf("nextPacketOutputDelay() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestRequestAckCoalesces(t *testing.T) {
	s := NewSession(1, true, 1400, nil, nil)
	s.transportProtocol = common.PacketTransport
	before := time.Now().UnixMicro()
	s.requestPacketAck()
	if !s.ackOnDataRecv.Load() {
		t.Fatal("ackOnDataRecv = false after requestAck()")
	}
	deadline := s.ackDeadline.Load()
	if deadline < before+packetAckDelay.Microseconds() || deadline > time.Now().UnixMicro()+packetAckDelay.Microseconds() {
		t.Fatalf("ackDeadline = %d, want about now + %v", deadline, packetAckDelay)
	}
	select {
	case <-s.packetOutputWakeup:
	default:
		t.Fatal("requestAck() didn't wake up the output loop")
	}

	// A second request while the first is pending must not delay the ACK
	// or wake up the output loop again.
	time.Sleep(200 * time.Microsecond)
	s.requestPacketAck()
	if got := s.ackDeadline.Load(); got != deadline {
		t.Fatalf("ackDeadline changed from %d to %d by a pending request", deadline, got)
	}
	select {
	case <-s.packetOutputWakeup:
		t.Fatal("pending requestAck() woke up the output loop again")
	default:
	}
}

// ---------- CLOSE ----------

func TestCloseAtomicPublicationOrder(t *testing.T) {
	t.Run("remote close publishes seq and deadline before flag", func(t *testing.T) {
		s, _, _ := newTestPacketSession(t)
		baseTime := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
		s.clock.SetTime(baseTime)
		s.lastTXTime.Store(baseTime.UnixMicro())
		s.heartbeatJitter = 0

		closeReq := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
		closeReq.metadata.(*sessionStruct).seq = 2
		if err := s.input(closeReq); err != nil {
			t.Fatalf("input(closeSessionRequest) failed: %v", err)
		}
		if !s.isRemoteClosePending() {
			t.Fatal("isRemoteClosePending() = false, want true")
		}
		if got := s.remoteCloseSeq.Load(); got != 2 {
			t.Fatalf("remoteCloseSeq = %d, want 2", got)
		}
		wantDeadline := baseTime.Add(s.remoteCloseGracePeriod()).UnixMicro()
		if got := s.remoteCloseDeadline.Load(); got != wantDeadline {
			t.Fatalf("remoteCloseDeadline = %d, want %d", got, wantDeadline)
		}

		// Running output immediately at baseTime must wait for the grace period rather than closing early.
		s.runOutputOncePacket()
		select {
		case <-s.closedChan:
			t.Fatal("session closed before remoteCloseGracePeriod elapsed")
		default:
		}
	})

	t.Run("local close initializes progress timestamp before closingChan", func(t *testing.T) {
		s, receiverConn, block := newTestPacketSession(t)
		baseTime := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
		s.clock.SetTime(baseTime)
		s.lastTXTime.Store(baseTime.UnixMicro())
		s.heartbeatJitter = 0
		s.openSessionRequestSent.Store(true)
		close(s.ready)

		// Simulate a segment that already reached closeDataTxLimit before Close() was called.
		seg := testDataSegment(1, 0, []byte("retry"), common.PacketTransport)
		seg.txCount = closeDataTxLimit
		seg.txTime = baseTime.Add(-maxBackOffDuration).UnixMicro()
		seg.txTimeout = time.Second
		if !s.sendBuf.Insert(seg) {
			t.Fatal("failed to insert segment into sendBuf")
		}
		s.nextSend.Store(1)
		s.nextRetransmissionTime.Store(0)
		// Clear initial progress time to verify Close() refreshes it before closingChan is visible.
		s.lastCloseProgressTime.Store(0)

		if err := s.Close(); err != nil {
			t.Fatalf("Close() failed: %v", err)
		}
		if _, err := s.Write([]byte("after-close")); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("Write() after Close() = %v, want %v", err, io.ErrClosedPipe)
		}

		// Immediately after Close(), stall timeout has not elapsed yet: segment should retransmit, not abort.
		s.runOutputOncePacket()
		select {
		case <-s.closedChan:
			t.Fatal("session aborted immediately on Close() before closeDrainStallTimeout")
		default:
		}
		meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
		if das, ok := meta.(*dataAckStruct); !ok || das.seq != 0 {
			t.Fatalf("packet metadata = %v, want retransmitted data seq 0", meta)
		}

		// Once closeDrainStallTimeout elapses without ACK progress, the session aborts cleanly.
		s.clock.Advance(maxBackOffDuration)
		s.runOutputOncePacket()
		meta = decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
		if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionRequest || ss.seq != 1 {
			t.Fatalf("abort packet = %v, want closeSessionRequest seq 1", meta)
		}
		select {
		case <-s.closedChan:
		default:
			t.Fatal("session did not finalize after closeDrainStallTimeout")
		}
	})
}

func TestPacketCloseRequestGatedOnPriorAckAndRetransmitted(t *testing.T) {
	s, receiverConn, block := newTestPacketSession(t)
	s.clock.SetTime(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
	s.lastTXTime.Store(s.clock.Now().UnixMicro())
	s.heartbeatJitter = 0
	s.openSessionRequestSent.Store(true)
	close(s.ready)

	for seq := uint32(0); seq < 2; seq++ {
		if !s.sendQueue.Insert(testDataSegment(1, seq, []byte{byte('a' + seq)}, common.PacketTransport)) {
			t.Fatalf("failed to queue data segment %d", seq)
		}
	}
	s.nextSend.Store(2)
	if err := s.Close(); err != nil {
		t.Fatalf("Close() failed: %v", err)
	}

	// Both data segments are sent, while closeSessionRequest waits in sendQueue for ACKs.
	s.runOutputOncePacket()
	for wantSeq := uint32(0); wantSeq < 2; wantSeq++ {
		meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
		das, ok := meta.(*dataAckStruct)
		if !ok || das.Protocol() != dataClientToServer || das.seq != wantSeq {
			t.Fatalf("packet %d metadata = %v, want dataClientToServer seq %d", wantSeq, meta, wantSeq)
		}
	}
	expectNoPacketForTest(t, receiverConn)
	if s.closeRequestSent.Load() {
		t.Fatal("closeSessionRequest was sent before prior data was acknowledged")
	}

	// Partial ACK leaves seq 1 unacknowledged; closeSessionRequest still waits.
	ack1 := testServerDataSegment(0, nil)
	ack1.metadata.(*dataAckStruct).protocol = uint8(ackServerToClient)
	ack1.metadata.(*dataAckStruct).unAckSeq = 1
	ack1.metadata.(*dataAckStruct).windowSize = 16
	if err := s.input(ack1); err != nil {
		t.Fatalf("input(ack 1) failed: %v", err)
	}
	s.runOutputOncePacket()
	expectNoPacketForTest(t, receiverConn)

	// Lost seq 1 is retransmitted at its RTO while closeSessionRequest remains gated.
	s.clock.Advance(4 * time.Second)
	s.runOutputOncePacket()
	meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
	if das, ok := meta.(*dataAckStruct); !ok || das.seq != 1 {
		t.Fatalf("retransmitted metadata = %v, want data seq 1", meta)
	}
	expectNoPacketForTest(t, receiverConn)

	// Acknowledge seq 1 with a zero receive window: closeSessionRequest can now be sent.
	ack2 := testServerDataSegment(0, nil)
	ack2.metadata.(*dataAckStruct).protocol = uint8(ackServerToClient)
	ack2.metadata.(*dataAckStruct).unAckSeq = 2
	ack2.metadata.(*dataAckStruct).windowSize = 0
	if err := s.input(ack2); err != nil {
		t.Fatalf("input(ack 2) failed: %v", err)
	}
	s.runOutputOncePacket()
	meta = decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
	if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionRequest || ss.seq != 2 {
		t.Fatalf("close metadata = %v, want closeSessionRequest seq 2", meta)
	}

	// Without closeSessionResponse, closeSessionRequest retransmits up to closeRequestTxLimit and then finalizes.
	for attempt := 2; attempt <= closeRequestTxLimit; attempt++ {
		s.clock.Advance(maxBackOffDuration)
		s.runOutputOncePacket()
		meta = decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
		if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionRequest {
			t.Fatalf("retransmitted close attempt %d = %v, want closeSessionRequest", attempt, meta)
		}
	}
	s.clock.Advance(maxBackOffDuration)
	s.runOutputOncePacket()
	select {
	case <-s.closedChan:
	default:
		t.Fatal("session did not finalize after closeSessionRequest retry limit")
	}
	if s.outputHasErr.Load() {
		t.Fatal("outputHasErr = true after graceful close retry exhaustion, want false")
	}
}

func TestPacketOrphanCloseStallTimeout(t *testing.T) {
	s, receiverConn, block := newTestPacketSession(t)
	s.clock.SetTime(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
	s.lastTXTime.Store(s.clock.Now().UnixMicro())
	s.heartbeatJitter = 0
	s.openSessionRequestSent.Store(true)
	close(s.ready)

	if !s.sendQueue.Insert(testDataSegment(1, 0, []byte("orphan"), common.PacketTransport)) {
		t.Fatal("failed to queue data segment")
	}
	s.nextSend.Store(1)
	if err := s.Close(); err != nil {
		t.Fatalf("Close() failed: %v", err)
	}

	s.runOutputOncePacket()
	_ = readPacketForTest(t, receiverConn)

	for tx := 2; tx <= closeDataTxLimit; tx++ {
		s.clock.Advance(maxBackOffDuration)
		s.runOutputOncePacket()
		_ = readPacketForTest(t, receiverConn)
	}
	s.clock.Advance(maxBackOffDuration)
	s.runOutputOncePacket()
	meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
	if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionRequest || ss.seq != 1 {
		t.Fatalf("abort packet = %v, want best-effort closeSessionRequest seq 1", meta)
	}
	select {
	case <-s.closedChan:
	default:
		t.Fatal("stalled closing session did not finalize")
	}
}

func TestPacketCloseStallTimeoutWhenSendQueueBlocked(t *testing.T) {
	tests := []struct {
		name           string
		setupBlocked   func(t *testing.T, s *Session)
		tickPeer       func(t *testing.T, s *Session)
		wantAbortSeq   uint32
		expectAbortPkt bool
	}{
		{
			name: "zero remote receive window with empty sendBuf",
			setupBlocked: func(t *testing.T, s *Session) {
				s.openSessionRequestSent.Store(true)
				s.remoteWindowSize.Store(0)
				if !s.sendQueue.Insert(testDataSegment(1, 0, []byte("blocked"), common.PacketTransport)) {
					t.Fatal("failed to insert data segment into sendQueue")
				}
				s.nextSend.Store(1)
			},
			tickPeer: func(t *testing.T, s *Session) {
				ack := testServerDataSegment(0, nil)
				ack.metadata.(*dataAckStruct).protocol = uint8(ackServerToClient)
				ack.metadata.(*dataAckStruct).unAckSeq = 0
				ack.metadata.(*dataAckStruct).windowSize = 0
				if err := s.input(ack); err != nil {
					t.Fatalf("input(zero-window ack) failed: %v", err)
				}
			},
			wantAbortSeq:   1,
			expectAbortPkt: true,
		},
		{
			name: "opening client session with ACKed open request and no open response",
			setupBlocked: func(t *testing.T, s *Session) {
				s.state.Store(int32(sessionAttached))
				s.openSessionRequestSent.Store(true)
				if !s.sendQueue.Insert(testDataSegment(1, 1, []byte("deferred"), common.PacketTransport)) {
					t.Fatal("failed to insert data segment into sendQueue")
				}
				s.nextSend.Store(2)
			},
			tickPeer: func(t *testing.T, s *Session) {
				ack := testServerDataSegment(0, nil)
				ack.metadata.(*dataAckStruct).protocol = uint8(ackServerToClient)
				ack.metadata.(*dataAckStruct).unAckSeq = 1
				ack.metadata.(*dataAckStruct).windowSize = 16
				if err := s.input(ack); err != nil {
					t.Fatalf("input(ack without open response) failed: %v", err)
				}
			},
			wantAbortSeq:   2,
			expectAbortPkt: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s, receiverConn, block := newTestPacketSession(t)
			baseTime := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
			s.clock.SetTime(baseTime)
			s.lastTXTime.Store(baseTime.UnixMicro())
			s.heartbeatJitter = 500 * time.Millisecond
			close(s.ready)

			test.setupBlocked(t, s)
			if err := s.Close(); err != nil {
				t.Fatalf("Close() failed: %v", err)
			}

			// Output delay must be bounded by closeDrainStallTimeout even when sendBuf is empty.
			if got := s.nextPacketOutputDelay(); got != closeDrainStallTimeout {
				t.Fatalf("nextPacketOutputDelay() = %v, want %v", got, closeDrainStallTimeout)
			}

			// Periodic peer ACKs before closeDrainStallTimeout must not keep the closing session alive forever.
			for sec := 1; sec < int(closeDrainStallTimeout/time.Second); sec++ {
				s.clock.Advance(time.Second)
				s.lastTXTime.Store(s.clock.Now().UnixMicro())
				test.tickPeer(t, s)
				s.runOutputOncePacket()
				select {
				case <-s.closedChan:
					t.Fatalf("session closed after %ds, before closeDrainStallTimeout (%v)", sec, closeDrainStallTimeout)
				default:
				}
			}

			s.clock.Advance(time.Second)
			s.lastTXTime.Store(s.clock.Now().UnixMicro())
			s.runOutputOncePacket()
			if test.expectAbortPkt {
				meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
				if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionRequest || ss.seq != test.wantAbortSeq {
					t.Fatalf("abort packet = %v, want closeSessionRequest seq %d", meta, test.wantAbortSeq)
				}
			}
			select {
			case <-s.closedChan:
			default:
				t.Fatal("blocked closing session did not finalize after closeDrainStallTimeout")
			}
		})
	}
}

func TestDeliverSegmentUnblocksOnSessionClose(t *testing.T) {
	underlay := newBaseUnderlay(false, 1400, nil)
	session := NewSession(1, false, 1400, nil, nil)
	seg := testDataSegment(1, 1, []byte("a"), common.StreamTransport)

	for i := 0; i < segmentChanCapacity; i++ {
		session.recvChan <- seg
	}

	done := make(chan bool)
	go func() {
		done <- underlay.deliverSegmentToSession(session, seg)
	}()

	select {
	case delivered := <-done:
		t.Fatalf("deliverSegmentToSession() returned before close: %v", delivered)
	case <-time.After(100 * time.Millisecond):
	}

	if err := session.Close(); err != nil {
		t.Fatalf("session.Close() failed: %v", err)
	}

	select {
	case delivered := <-done:
		if delivered {
			t.Fatalf("deliverSegmentToSession() = true, want false")
		}
	case <-time.After(time.Second):
		t.Fatalf("deliverSegmentToSession() didn't return after session close")
	}
}

func TestStreamUnderlayIgnoresResponsesForClosedSession(t *testing.T) {
	underlay := &StreamUnderlay{
		baseUnderlay: *newBaseUnderlay(true, 1400, nil),
	}
	session := NewSession(1, true, 1400, nil, nil)
	if err := underlay.baseUnderlay.AddSession(session, nil); err != nil {
		t.Fatalf("AddSession() failed: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("session.Close() failed: %v", err)
	}

	if err := underlay.onOpenSessionResponse(testSessionSegment(openSessionResponse, 1, common.StreamTransport)); err != nil {
		t.Fatalf("onOpenSessionResponse() failed: %v", err)
	}
	if err := underlay.onCloseSession(testSessionSegment(closeSessionResponse, 1, common.StreamTransport)); err != nil {
		t.Fatalf("onCloseSession() failed: %v", err)
	}
}

func TestPacketUnderlayIgnoresResponsesForClosedSession(t *testing.T) {
	underlay := &PacketUnderlay{
		baseUnderlay: *newBaseUnderlay(true, 1400, nil),
	}
	session := NewSession(1, true, 1400, nil, nil)
	if err := underlay.baseUnderlay.AddSession(session, nil); err != nil {
		t.Fatalf("AddSession() failed: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("session.Close() failed: %v", err)
	}

	if err := underlay.onOpenSessionResponse(testSessionSegment(openSessionResponse, 1, common.PacketTransport)); err != nil {
		t.Fatalf("onOpenSessionResponse() failed: %v", err)
	}
	if err := underlay.onCloseSession(testSessionSegment(closeSessionResponse, 1, common.PacketTransport)); err != nil {
		t.Fatalf("onCloseSession() failed: %v", err)
	}
}

func TestPacketReceiverSequenceAwareClose(t *testing.T) {
	tests := []struct {
		name    string
		drive   func(t *testing.T, s *Session, receiverConn net.PacketConn, block cipher.BlockCipher)
		want    string
		wantErr error
	}{
		{
			name: "in-order close returns EOF",
			drive: func(t *testing.T, s *Session, receiverConn net.PacketConn, block cipher.BlockCipher) {
				if err := s.input(testServerDataSegment(0, []byte("alpha"))); err != nil {
					t.Fatalf("input(seq 0) failed: %v", err)
				}
				closeReq := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				closeReq.metadata.(*sessionStruct).seq = 1
				if err := s.input(closeReq); err != nil {
					t.Fatalf("input(closeSessionRequest) failed: %v", err)
				}
				meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
				if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionResponse {
					t.Fatalf("response metadata = %v, want closeSessionResponse", meta)
				}
			},
			want:    "alpha",
			wantErr: io.EOF,
		},
		{
			name: "reordered close waits for missing segment then returns EOF",
			drive: func(t *testing.T, s *Session, receiverConn net.PacketConn, block cipher.BlockCipher) {
				if err := s.input(testServerDataSegment(0, []byte("alpha"))); err != nil {
					t.Fatalf("input(seq 0) failed: %v", err)
				}
				closeReq := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				closeReq.metadata.(*sessionStruct).seq = 2
				if err := s.input(closeReq); err != nil {
					t.Fatalf("input(closeSessionRequest) failed: %v", err)
				}
				select {
				case <-s.closedChan:
					t.Fatal("session closed while earlier segment seq 1 was still missing")
				default:
				}
				s.clock.Advance(10 * time.Millisecond)
				if err := s.input(testServerDataSegment(1, []byte("beta"))); err != nil {
					t.Fatalf("input(seq 1) failed: %v", err)
				}
				meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
				if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionResponse {
					t.Fatalf("response metadata = %v, want closeSessionResponse", meta)
				}
			},
			want:    "alphabeta",
			wantErr: io.EOF,
		},
		{
			name: "truncated close reports ErrUnexpectedEOF after grace period",
			drive: func(t *testing.T, s *Session, receiverConn net.PacketConn, block cipher.BlockCipher) {
				if err := s.input(testServerDataSegment(0, []byte("alpha"))); err != nil {
					t.Fatalf("input(seq 0) failed: %v", err)
				}
				closeReq := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				closeReq.metadata.(*sessionStruct).seq = 2
				if err := s.input(closeReq); err != nil {
					t.Fatalf("input(closeSessionRequest) failed: %v", err)
				}
				s.clock.Advance(s.remoteCloseGracePeriod())
				s.runOutputOncePacket()
				meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
				if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionResponse {
					t.Fatalf("response metadata = %v, want closeSessionResponse", meta)
				}
			},
			want:    "alpha",
			wantErr: io.ErrUnexpectedEOF,
		},
		{
			name: "synthetic lower-seq close during grace period does not mask truncation",
			drive: func(t *testing.T, s *Session, receiverConn net.PacketConn, block cipher.BlockCipher) {
				if err := s.input(testServerDataSegment(0, []byte("alpha"))); err != nil {
					t.Fatalf("input(seq 0) failed: %v", err)
				}
				closeReq := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				closeReq.metadata.(*sessionStruct).seq = 2
				if err := s.input(closeReq); err != nil {
					t.Fatalf("input(closeSessionRequest seq 2) failed: %v", err)
				}
				// Flush the delayed ACK requested by the initial out-of-order close.
				s.clock.Advance(packetAckDelay)
				s.runOutputOncePacket()
				ackMeta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
				if das, ok := ackMeta.(*dataAckStruct); !ok || das.Protocol() != ackClientToServer || das.unAckSeq != 1 {
					t.Fatalf("ack metadata = %v, want ackClientToServer unAckSeq 1", ackMeta)
				}

				// Peer's PacketUnderlay replies to the unknown-session ACK with closeSessionRequest(seq = unAckSeq = 1).
				syntheticClose := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				syntheticClose.metadata.(*sessionStruct).seq = 1
				if err := s.input(syntheticClose); err != nil {
					t.Fatalf("input(synthetic closeSessionRequest seq 1) failed: %v", err)
				}
				select {
				case <-s.closedChan:
					t.Fatal("session closed early on synthetic lower-seq closeSessionRequest")
				default:
				}
				if s.ackOnDataRecv.Load() {
					t.Fatal("synthetic closeSessionRequest at nextRecv scheduled another ACK, risking an ACK storm")
				}

				s.clock.Advance(s.remoteCloseGracePeriod())
				s.runOutputOncePacket()
				meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
				if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionResponse {
					t.Fatalf("response metadata = %v, want closeSessionResponse", meta)
				}
			},
			want:    "alpha",
			wantErr: io.ErrUnexpectedEOF,
		},
		{
			name: "synthetic lower-seq close during grace period still completes on delayed segment",
			drive: func(t *testing.T, s *Session, receiverConn net.PacketConn, block cipher.BlockCipher) {
				if err := s.input(testServerDataSegment(0, []byte("alpha"))); err != nil {
					t.Fatalf("input(seq 0) failed: %v", err)
				}
				closeReq := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				closeReq.metadata.(*sessionStruct).seq = 2
				if err := s.input(closeReq); err != nil {
					t.Fatalf("input(closeSessionRequest seq 2) failed: %v", err)
				}
				syntheticClose := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				syntheticClose.metadata.(*sessionStruct).seq = 1
				if err := s.input(syntheticClose); err != nil {
					t.Fatalf("input(synthetic closeSessionRequest seq 1) failed: %v", err)
				}
				select {
				case <-s.closedChan:
					t.Fatal("session closed early before delayed segment arrived")
				default:
				}

				s.clock.Advance(10 * time.Millisecond)
				if err := s.input(testServerDataSegment(1, []byte("beta"))); err != nil {
					t.Fatalf("input(seq 1) failed: %v", err)
				}
				meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
				if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionResponse {
					t.Fatalf("response metadata = %v, want closeSessionResponse", meta)
				}
			},
			want:    "alphabeta",
			wantErr: io.EOF,
		},
		{
			name: "synthetic close at nextRecv with higher-seq buffered segment reports ErrUnexpectedEOF",
			drive: func(t *testing.T, s *Session, receiverConn net.PacketConn, block cipher.BlockCipher) {
				if err := s.input(testServerDataSegment(0, []byte("alpha"))); err != nil {
					t.Fatalf("input(seq 0) failed: %v", err)
				}
				if err := s.input(testServerDataSegment(2, []byte("gamma"))); err != nil {
					t.Fatalf("input(seq 2) failed: %v", err)
				}
				// Clear the data-triggered ACK flag so we can check syntheticClose behavior directly.
				s.ackOnDataRecv.Store(false)

				syntheticClose := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				syntheticClose.metadata.(*sessionStruct).seq = 1
				if err := s.input(syntheticClose); err != nil {
					t.Fatalf("input(synthetic closeSessionRequest seq 1) failed: %v", err)
				}
				select {
				case <-s.closedChan:
					t.Fatal("session closed immediately as clean EOF while seq 2 was buffered past missing seq 1")
				default:
				}
				if s.ackOnDataRecv.Load() {
					t.Fatal("synthetic closeSessionRequest at nextRecv scheduled an ACK")
				}

				s.clock.Advance(s.remoteCloseGracePeriod())
				s.runOutputOncePacket()
				meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
				if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionResponse {
					t.Fatalf("response metadata = %v, want closeSessionResponse", meta)
				}
			},
			want:    "alpha",
			wantErr: io.ErrUnexpectedEOF,
		},
		{
			name: "higher-seq close after synthetic close raises target close seq",
			drive: func(t *testing.T, s *Session, receiverConn net.PacketConn, block cipher.BlockCipher) {
				if err := s.input(testServerDataSegment(0, []byte("alpha"))); err != nil {
					t.Fatalf("input(seq 0) failed: %v", err)
				}
				if err := s.input(testServerDataSegment(2, []byte("gamma"))); err != nil {
					t.Fatalf("input(seq 2) failed: %v", err)
				}
				syntheticClose := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				syntheticClose.metadata.(*sessionStruct).seq = 1
				if err := s.input(syntheticClose); err != nil {
					t.Fatalf("input(synthetic closeSessionRequest seq 1) failed: %v", err)
				}
				realClose := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				realClose.metadata.(*sessionStruct).seq = 4
				if err := s.input(realClose); err != nil {
					t.Fatalf("input(closeSessionRequest seq 4) failed: %v", err)
				}
				// Filling gap at seq 1 advances nextRecv to 3, which is still < 4 (seq 3 missing).
				if err := s.input(testServerDataSegment(1, []byte("beta"))); err != nil {
					t.Fatalf("input(seq 1) failed: %v", err)
				}
				select {
				case <-s.closedChan:
					t.Fatal("session closed at nextRecv=3 when closeSessionRequest seq=4 still had seq 3 missing")
				default:
				}

				s.clock.Advance(s.remoteCloseGracePeriod())
				s.runOutputOncePacket()
				meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
				if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionResponse {
					t.Fatalf("response metadata = %v, want closeSessionResponse", meta)
				}
			},
			want:    "alphabetagamma",
			wantErr: io.ErrUnexpectedEOF,
		},
		{
			name: "quota exhausted close finishes immediately without truncation error",
			drive: func(t *testing.T, s *Session, receiverConn net.PacketConn, block cipher.BlockCipher) {
				if err := s.input(testServerDataSegment(0, []byte("alpha"))); err != nil {
					t.Fatalf("input(seq 0) failed: %v", err)
				}
				closeReq := testSessionSegment(closeSessionRequest, 1, common.PacketTransport)
				closeReq.metadata.(*sessionStruct).seq = 3
				closeReq.metadata.(*sessionStruct).statusCode = uint8(statusQuotaExhausted)
				if err := s.input(closeReq); err != nil {
					t.Fatalf("input(quota closeSessionRequest) failed: %v", err)
				}
				if s.isRemoteClosePending() {
					t.Fatal("isRemoteClosePending() = true after immediate quota close")
				}
				meta := decodePacketMetadataForTest(t, block, readPacketForTest(t, receiverConn))
				if ss, ok := meta.(*sessionStruct); !ok || ss.Protocol() != closeSessionResponse {
					t.Fatalf("response metadata = %v, want closeSessionResponse", meta)
				}
			},
			want:    "alpha",
			wantErr: io.EOF,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s, receiverConn, block := newTestPacketSession(t)
			s.clock.SetTime(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
			s.lastTXTime.Store(s.clock.Now().UnixMicro())
			s.heartbeatJitter = 0
			test.drive(t, s, receiverConn, block)

			var got bytes.Buffer
			buf := make([]byte, 16)
			for {
				n, err := s.Read(buf)
				got.Write(buf[:n])
				if err != nil {
					if !errors.Is(err, test.wantErr) {
						t.Fatalf("final Read() error = %v, want %v", err, test.wantErr)
					}
					break
				}
			}
			if got.String() != test.want {
				t.Fatalf("read payload = %q, want %q", got.String(), test.want)
			}
		})
	}
}

// TestPacketWriteThenCloseUnderLoss verifies that closing immediately after
// writing over a lossy UDP path still retransmits lost segments and delivers
// the complete stream before EOF.
func TestPacketWriteThenCloseUnderLoss(t *testing.T) {
	newLossFilter := func(seed int64) func([]byte) bool {
		var mu sync.Mutex
		rng := mrand.New(mrand.NewSource(seed))
		return func(p []byte) bool {
			mu.Lock()
			defer mu.Unlock()
			// Drop about 1 in 15 large datagrams and occasional control datagrams.
			if len(p) >= 512 {
				return rng.Intn(15) == 0
			}
			return rng.Intn(25) == 0
		}
	}

	port, err := common.UnusedUDPPort()
	if err != nil {
		t.Fatalf("common.UnusedUDPPort() failed: %v", err)
	}
	address := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port}
	server := NewMux(false).
		SetServerUsers(users).
		SetPacketListenerFactory(&filterPacketListenerFactory{shouldDropWrite: newLossFilter(1001)}).
		SetEndpoints([]UnderlayProperties{NewUnderlayProperties(1400, common.PacketTransport, address, nil)})
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start() failed: %v", err)
	}
	defer server.Close()

	client := NewMux(true).
		SetClientUserNamePassword("xiaochitang", cipher.HashPassword([]byte("kuiranbudong"), []byte("xiaochitang"))).
		SetClientMultiplexFactor(2).
		SetPacketDialer(&filterPacketDialer{shouldDropWrite: newLossFilter(2002)}).
		SetEndpoints([]UnderlayProperties{NewUnderlayProperties(1400, common.PacketTransport, nil, address)})
	defer client.Close()

	payload := make([]byte, 256*1024)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}

	for run := 0; run < 5; run++ {
		acceptedCh := make(chan net.Conn, 1)
		go func() {
			conn, err := server.Accept()
			if err == nil {
				acceptedCh <- conn
			}
		}()

		conn, err := client.DialContext(context.Background())
		if err != nil {
			t.Fatalf("run %d DialContext() failed: %v", run, err)
		}
		if n, err := conn.Write(payload); err != nil || n != len(payload) {
			t.Fatalf("run %d Write() = (%d, %v), want (%d, nil)", run, n, err, len(payload))
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("run %d Close() failed: %v", run, err)
		}

		var accepted net.Conn
		select {
		case accepted = <-acceptedCh:
		case <-time.After(15 * time.Second):
			t.Fatalf("run %d timed out waiting for server Accept()", run)
		}
		_ = accepted.SetReadDeadline(time.Now().Add(15 * time.Second))
		got, err := io.ReadAll(accepted)
		_ = accepted.Close()
		if err != nil {
			t.Fatalf("run %d server ReadAll() failed: %v (got %d bytes)", run, err, len(got))
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("run %d server read %d bytes, want %d matching bytes", run, len(got), len(payload))
		}
	}
}

// TestPacketCloseDoesNotBlockWhenWindowFullAndPathDead verifies that closing
// many sessions sequentially with full unacknowledged send windows after the
// path goes away does not stall the caller of Close.
func TestPacketCloseDoesNotBlockWhenWindowFullAndPathDead(t *testing.T) {
	var blackhole atomic.Bool
	dropWhenDead := func([]byte) bool {
		return blackhole.Load()
	}

	port, err := common.UnusedUDPPort()
	if err != nil {
		t.Fatalf("common.UnusedUDPPort() failed: %v", err)
	}
	address := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port}
	server := NewMux(false).
		SetServerUsers(users).
		SetPacketListenerFactory(&filterPacketListenerFactory{shouldDropWrite: dropWhenDead}).
		SetEndpoints([]UnderlayProperties{NewUnderlayProperties(1400, common.PacketTransport, address, nil)})
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start() failed: %v", err)
	}
	defer server.Close()

	client := NewMux(true).
		SetClientUserNamePassword("xiaochitang", cipher.HashPassword([]byte("kuiranbudong"), []byte("xiaochitang"))).
		SetClientMultiplexFactor(4).
		SetPacketDialer(&filterPacketDialer{shouldDropWrite: dropWhenDead}).
		SetEndpoints([]UnderlayProperties{NewUnderlayProperties(1400, common.PacketTransport, nil, address)})
	defer client.Close()

	const numSessions = 64
	warmup := bytes.Repeat([]byte("w"), 32*1024)
	afterDead := bytes.Repeat([]byte("d"), 64*1024)
	clientConns := make([]net.Conn, 0, numSessions)
	serverConns := make([]net.Conn, 0, numSessions)

	for i := 0; i < numSessions; i++ {
		c, err := client.DialContext(context.Background())
		if err != nil {
			t.Fatalf("session %d DialContext() failed: %v", i, err)
		}
		if _, err := c.Write(warmup); err != nil {
			t.Fatalf("session %d warmup Write() failed: %v", i, err)
		}
		s, err := server.Accept()
		if err != nil {
			t.Fatalf("session %d Accept() failed: %v", i, err)
		}
		buf := make([]byte, len(warmup))
		_ = s.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(s, buf); err != nil {
			t.Fatalf("session %d warmup ReadFull() failed: %v", i, err)
		}
		if _, err := s.Write([]byte("ok")); err != nil {
			t.Fatalf("session %d ack Write() failed: %v", i, err)
		}
		ackBuf := make([]byte, 2)
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(c, ackBuf); err != nil {
			t.Fatalf("session %d ack ReadFull() failed: %v", i, err)
		}
		clientConns = append(clientConns, c)
		serverConns = append(serverConns, s)
	}

	// Cut the path, write 64 KiB on each session to fill its window and sendQueue,
	// then close all 64 sessions sequentially.
	blackhole.Store(true)
	for i, c := range clientConns {
		if _, err := c.Write(afterDead); err != nil {
			t.Fatalf("session %d dead-path Write() failed: %v", i, err)
		}
	}

	start := time.Now()
	for i, c := range clientConns {
		if err := c.Close(); err != nil {
			t.Fatalf("session %d Close() failed: %v", i, err)
		}
	}
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("closing %d sessions with full windows took %v, want <= 500ms", numSessions, elapsed)
	}

	for _, s := range serverConns {
		_ = s.Close()
	}
}

// ---------- OTHERS ----------

func TestSessionReceiveWindowSize(t *testing.T) {
	s := NewSession(1, false, 1400, nil, nil)
	if got := s.recvQueue.Remaining(); got != segmentTreeCapacity {
		t.Fatalf("recvQueue capacity = %d, want %d", got, segmentTreeCapacity)
	}
	if got := s.receiveWindowSize(); got != segmentTreeCapacity {
		t.Fatalf("receiveWindowSize() = %d, want %d", got, segmentTreeCapacity)
	}

	if !s.recvBuf.Insert(testDataSegment(1, 1, []byte("a"), common.PacketTransport)) {
		t.Fatalf("insert segment to recvBuf failed")
	}
	if got := s.receiveWindowSize(); got != segmentTreeCapacity-1 {
		t.Fatalf("receiveWindowSize() with recvBuf = %d, want %d", got, segmentTreeCapacity-1)
	}

	if !s.recvQueue.Insert(testDataSegment(1, 2, []byte("b"), common.PacketTransport)) {
		t.Fatalf("insert segment to recvQueue failed")
	}
	if got := s.receiveWindowSize(); got != segmentTreeCapacity-2 {
		t.Fatalf("receiveWindowSize() with recvBuf and recvQueue = %d, want %d", got, segmentTreeCapacity-2)
	}
}

func TestScheduleControllerSetRemainingTimeZero(t *testing.T) {
	sc := &ScheduleController{}
	if sc.IsDisabled() {
		t.Fatal("new ScheduleController should not be disabled")
	}
	sc.SetRemainingTime(0)
	if !sc.IsDisabled() {
		t.Fatal("ScheduleController.IsDisabled() = false immediately after SetRemainingTime(0), want true")
	}
	if sc.IncPending() {
		t.Fatal("ScheduleController.IncPending() = true after SetRemainingTime(0), want false")
	}
}

func TestSessionDeadlineWakeupAndPersistence(t *testing.T) {
	s := NewSession(1, true, 1400, nil, nil)
	s.transportProtocol = common.StreamTransport
	s.forwardStateTo(sessionAttached)

	// Set a long read deadline, block Read() in a goroutine, then immediately expire it.
	if err := s.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline() failed: %v", err)
	}
	readErrCh := make(chan error, 1)
	go func() {
		buf := make([]byte, 4)
		_, err := s.Read(buf)
		readErrCh <- err
	}()
	time.Sleep(30 * time.Millisecond)
	start := time.Now()
	if err := s.SetReadDeadline(time.Now()); err != nil {
		t.Fatalf("SetReadDeadline(now) failed: %v", err)
	}
	select {
	case err := <-readErrCh:
		if !errors.Is(err, stderror.ErrTimeout) {
			t.Fatalf("Read() err = %v, want ErrTimeout", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("Read() took %v to wake up after deadline update", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("Read() did not wake up when SetReadDeadline(now) was called")
	}

	// Deadline persists across reads until cleared with zero time.
	if err := s.SetReadDeadline(time.Now().Add(80 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline() failed: %v", err)
	}
	if !s.recvQueue.Insert(testDataSegment(1, 0, []byte("ab"), common.StreamTransport)) {
		t.Fatal("insert segment to recvQueue failed")
	}
	first := make([]byte, 2)
	if _, err := s.Read(first); err != nil {
		t.Fatalf("first Read() failed: %v", err)
	}
	second := make([]byte, 2)
	if _, err := s.Read(second); !errors.Is(err, stderror.ErrTimeout) {
		t.Fatalf("second Read() err = %v, want ErrTimeout", err)
	}

	// Clearing read deadline allows subsequent reads after deadline was previously expired.
	if err := s.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("SetReadDeadline(zero) failed: %v", err)
	}
	if !s.recvQueue.Insert(testDataSegment(1, 1, []byte("cd"), common.StreamTransport)) {
		t.Fatal("insert segment to recvQueue failed")
	}
	third := make([]byte, 2)
	if _, err := s.Read(third); err != nil || string(third) != "cd" {
		t.Fatalf("third Read() = %q, %v; want %q, nil", string(third), err, "cd")
	}
}

func TestSessionOnHandshakeTimeout(t *testing.T) {
	tests := []struct {
		name         string
		setup        func() (*Session, Underlay)
		wantDisabled bool
	}{
		{
			name: "client_stream_opening_disables_underlay",
			setup: func() (*Session, Underlay) {
				u := &StreamUnderlay{baseUnderlay: *newBaseUnderlay(true, 1400, nil)}
				s := NewSession(1, true, 1400, nil, nil)
				s.conn = u
				s.transportProtocol = common.StreamTransport
				s.forwardStateTo(sessionAttached)
				s.openSessionRequestSent.Store(true)
				return s, u
			},
			wantDisabled: true,
		},
		{
			name: "client_stream_before_open_sent_keeps_underlay_enabled",
			setup: func() (*Session, Underlay) {
				u := &StreamUnderlay{baseUnderlay: *newBaseUnderlay(true, 1400, nil)}
				s := NewSession(1, true, 1400, nil, nil)
				s.conn = u
				s.transportProtocol = common.StreamTransport
				s.forwardStateTo(sessionAttached)
				return s, u
			},
			wantDisabled: false,
		},
		{
			name: "client_stream_established_keeps_underlay_enabled",
			setup: func() (*Session, Underlay) {
				u := &StreamUnderlay{baseUnderlay: *newBaseUnderlay(true, 1400, nil)}
				s := NewSession(1, true, 1400, nil, nil)
				s.conn = u
				s.transportProtocol = common.StreamTransport
				s.forwardStateTo(sessionEstablished)
				s.openSessionRequestSent.Store(true)
				return s, u
			},
			wantDisabled: false,
		},
		{
			name: "server_stream_keeps_underlay_enabled",
			setup: func() (*Session, Underlay) {
				u := &StreamUnderlay{baseUnderlay: *newBaseUnderlay(false, 1400, nil)}
				s := NewSession(1, false, 1400, nil, nil)
				s.conn = u
				s.transportProtocol = common.StreamTransport
				s.forwardStateTo(sessionAttached)
				s.openSessionRequestSent.Store(true)
				return s, u
			},
			wantDisabled: false,
		},
		{
			name: "client_packet_opening_keeps_underlay_enabled",
			setup: func() (*Session, Underlay) {
				u := &PacketUnderlay{baseUnderlay: *newBaseUnderlay(true, 1400, nil)}
				s := NewSession(1, true, 1400, nil, nil)
				s.conn = u
				s.transportProtocol = common.PacketTransport
				s.forwardStateTo(sessionAttached)
				s.openSessionRequestSent.Store(true)
				return s, u
			},
			wantDisabled: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, u := tc.setup()
			s.OnHandshakeTimeout()
			if got := u.Scheduler().IsDisabled(); got != tc.wantDisabled {
				t.Fatalf("underlay.Scheduler().IsDisabled() = %v, want %v", got, tc.wantDisabled)
			}
		})
	}
}

// TestServerLowEntropySignalIsSticky verifies that the server keeps using
// low entropy after a client switches back to regular data segments.
func TestServerLowEntropySignalIsSticky(t *testing.T) {
	s := NewSession(1, false, 1400, nil, testLowEntropyTrafficPattern(
		appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_48,
		appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_ROTATE_LEFT_1,
	))
	s.transportProtocol = common.StreamTransport

	for seq, protocol := range []protocolType{dataClientToServerLowEntropy, dataClientToServer} {
		seg := testDataSegment(1, uint32(seq), []byte{byte(seq)}, common.StreamTransport)
		seg.metadata.(*dataAckStruct).baseStruct.protocol = uint8(protocol)
		if err := s.input(seg); err != nil {
			t.Fatalf("input(%v) failed: %v", protocol, err)
		}
		if !s.clientUseLowEntropy.Load() {
			t.Fatalf("client signal is false after receiving %v", protocol)
		}
	}

	segments, _, err := collectSessionSegments(t, s, 1, func() (int, error) {
		return s.writeChunk([]byte("sticky response"))
	})
	if err != nil {
		t.Fatalf("writeChunk() failed: %v", err)
	}
	if got := segments[0].Protocol(); got != dataServerToClientLowEntropy {
		t.Fatalf("response protocol = %v, want %v", got, dataServerToClientLowEntropy)
	}
}

// TestLowEntropyApplicationAccountingAndQuota verifies that accounting
// and quota checks use application byte counts rather than encoded wire sizes.
func TestLowEntropyApplicationAccountingAndQuota(t *testing.T) {
	userName := t.Name() + "-" + time.Now().Format("150405.000000000")
	user := &appctlpb.User{
		Name: proto.String(userName),
		Quotas: []*appctlpb.Quota{{
			Days:      proto.Int32(1),
			Megabytes: proto.Int32(0),
		}},
	}
	s := NewSession(1, false, 1400, map[string]*appctlpb.User{userName: user}, testLowEntropyTrafficPattern(
		appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_56,
		appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_ROTATE_RIGHT_1,
	))
	s.transportProtocol = common.StreamTransport
	s.forwardStateTo(sessionEstablished)

	block, err := cipher.BlockCipherFromPassword([]byte(t.Name()), false)
	if err != nil {
		t.Fatalf("BlockCipherFromPassword() failed: %v", err)
	}
	block.SetBlockContext(cipher.BlockContext{UserName: userName})
	request := []byte("application request bytes")
	incoming := testDataSegment(1, 0, request, common.StreamTransport)
	incoming.metadata.(*dataAckStruct).baseStruct.protocol = uint8(dataClientToServerLowEntropy)
	incoming.block = block
	if err := s.input(incoming); err != nil {
		t.Fatalf("input() failed: %v", err)
	}

	readBuf := make([]byte, len(request))
	if n, err := s.Read(readBuf); err != nil || n != len(request) || !bytes.Equal(readBuf, request) {
		t.Fatalf("Read() = (%d, %v, %q), want (%d, nil, %q)", n, err, readBuf, len(request), request)
	}
	if got := (*s.uploadBytes.Load()).Load(); got != int64(len(request)) {
		t.Fatalf("user upload bytes = %d, want %d application bytes", got, len(request))
	}

	response := []byte("application response bytes")
	segments, n, err := collectSessionSegments(t, s, 1, func() (int, error) {
		return s.Write(response)
	})
	if err != nil || n != len(response) {
		t.Fatalf("Write() = (%d, %v), want (%d, nil)", n, err, len(response))
	}
	if segments[0].Protocol() != dataServerToClientLowEntropy {
		t.Fatalf("response protocol = %v, want %v", segments[0].Protocol(), dataServerToClientLowEntropy)
	}
	if got := (*s.downloadBytes.Load()).Load(); got != int64(len(response)) {
		t.Fatalf("user download bytes = %d, want %d application bytes", got, len(response))
	}

	if ok, err := s.checkQuota(userName); err != nil || !ok {
		t.Fatalf("checkQuota() before application limit = (%v, %v), want (true, nil)", ok, err)
	}
	(*s.uploadBytes.Load()).Add(1 << 20)
	if ok, err := s.checkQuota(userName); err != nil || ok {
		t.Fatalf("checkQuota() after application limit = (%v, %v), want (false, nil)", ok, err)
	}
}

// ---------- TEST HELPERS ----------

// newTestPacketSession returns an established client packet session that
// writes to receiverConn, plus the block cipher to decrypt its output.
func newTestPacketSession(t *testing.T) (*Session, net.PacketConn, cipher.BlockCipher) {
	t.Helper()
	block, err := cipher.BlockCipherFromPassword([]byte(t.Name()), true)
	if err != nil {
		t.Fatalf("BlockCipherFromPassword() failed: %v", err)
	}
	receiverConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.ListenPacket() receiver failed: %v", err)
	}
	t.Cleanup(func() { receiverConn.Close() })
	senderConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.ListenPacket() sender failed: %v", err)
	}
	t.Cleanup(func() { senderConn.Close() })
	sender := &PacketUnderlay{
		baseUnderlay: *newBaseUnderlay(true, 1400, nil),
		conn:         senderConn,
		serverAddr:   receiverConn.LocalAddr(),
		block:        block,
	}
	s := NewSession(1, true, 1400, nil, nil)
	s.conn = sender
	s.transportProtocol = common.PacketTransport
	s.remoteAddr = receiverConn.LocalAddr()
	s.forwardStateTo(sessionEstablished)
	return s, receiverConn, block.Clone()
}

// newTestOpeningPacketSession returns a client packet session that has sent
// its open session request and has not received the response.
func newTestOpeningPacketSession(t *testing.T) *Session {
	t.Helper()
	s, _, _ := newTestPacketSession(t)
	s.state.Store(int32(sessionAttached))
	return s
}

func testLowEntropyTrafficPattern(mode appctlpb.LowEntropyMode, rotation appctlpb.LowEntropyMaskRotation) *appctlpb.TrafficPattern {
	return &appctlpb.TrafficPattern{LowEntropy: &appctlpb.LowEntropyPattern{
		Mode:         mode.Enum(),
		MaskRotation: rotation.Enum(),
	}}
}

func testSessionSegment(protocol protocolType, sessionID uint32, transport common.TransportProtocol) *segment {
	return &segment{
		metadata: &sessionStruct{
			baseStruct: baseStruct{
				protocol: uint8(protocol),
			},
			sessionID: sessionID,
		},
		transport: transport,
	}
}

func testDataSegment(sessionID, seq uint32, payload []byte, transport common.TransportProtocol) *segment {
	return &segment{
		metadata: &dataAckStruct{
			baseStruct: baseStruct{
				protocol: uint8(dataClientToServer),
			},
			sessionID:  sessionID,
			seq:        seq,
			windowSize: uint16(segmentTreeCapacity),
			payloadLen: uint16(len(payload)),
		},
		payload:   append([]byte(nil), payload...),
		transport: transport,
	}
}

func testServerDataSegment(seq uint32, payload []byte) *segment {
	seg := testDataSegment(1, seq, payload, common.PacketTransport)
	seg.metadata.(*dataAckStruct).protocol = uint8(dataServerToClient)
	return seg
}

func collectSessionSegments(t *testing.T, s *Session, want int, write func() (int, error)) ([]*segment, int, error) {
	t.Helper()
	type writeResult struct {
		n   int
		err error
	}
	resultCh := make(chan writeResult, 1)
	go func() {
		n, err := write()
		resultCh <- writeResult{n: n, err: err}
	}()

	segments := make([]*segment, 0, want)
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for len(segments) < want {
		if seg, ok := s.sendQueue.DeleteMin(); ok {
			segments = append(segments, seg)
			continue
		}
		select {
		case <-s.sendQueue.chanNotEmptyEvent:
		case <-deadline.C:
			t.Fatalf("timed out collecting session segments: got %d, want %d", len(segments), want)
		}
	}
	select {
	case result := <-resultCh:
		return segments, result.n, result.err
	case <-deadline.C:
		t.Fatal("timed out waiting for session write")
		return nil, 0, nil
	}
}

func decodePacketMetadataForTest(t *testing.T, block cipher.BlockCipher, wire []byte) metadata {
	t.Helper()
	if len(wire) < packetNonHeaderPosition {
		t.Fatalf("packet length = %d, want at least %d", len(wire), packetNonHeaderPosition)
	}
	decrypted, err := block.Decrypt(wire[:packetNonHeaderPosition])
	if err != nil {
		t.Fatalf("Decrypt(metadata) failed: %v", err)
	}
	if isSessionProtocol(protocolType(decrypted[0])) {
		ss := &sessionStruct{}
		if err := ss.Unmarshal(decrypted); err != nil {
			t.Fatalf("sessionStruct.Unmarshal() failed: %v", err)
		}
		return ss
	}
	das := &dataAckStruct{}
	if err := das.Unmarshal(decrypted); err != nil {
		t.Fatalf("dataAckStruct.Unmarshal() failed: %v", err)
	}
	return das
}

type filterPacketConn struct {
	net.PacketConn
	shouldDropWrite func(p []byte) bool
}

func (c *filterPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.shouldDropWrite != nil && c.shouldDropWrite(p) {
		return len(p), nil
	}
	return c.PacketConn.WriteTo(p, addr)
}

type filterPacketDialer struct {
	shouldDropWrite func(p []byte) bool
}

func (d *filterPacketDialer) ListenPacket(ctx context.Context, network, laddr, raddr string) (net.PacketConn, error) {
	var lc net.ListenConfig
	conn, err := lc.ListenPacket(ctx, network, laddr)
	if err != nil {
		return nil, err
	}
	return &filterPacketConn{PacketConn: conn, shouldDropWrite: d.shouldDropWrite}, nil
}

type filterPacketListenerFactory struct {
	shouldDropWrite func(p []byte) bool
}

func (f *filterPacketListenerFactory) ListenPacket(ctx context.Context, network, address string) (net.PacketConn, error) {
	var lc net.ListenConfig
	conn, err := lc.ListenPacket(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &filterPacketConn{PacketConn: conn, shouldDropWrite: f.shouldDropWrite}, nil
}

// TestStreamSessionRecvByteLimit keeps the application from reading while a
// stream sender pushes as fast as the receive path accepts, then measures how
// many payload bytes one stalled session holds.
func TestStreamSessionRecvByteLimit(t *testing.T) {
	tests := []struct {
		name        string
		payloadSize int
		wantQueue   int
		wantTotal   int
	}{
		{"maxPDU", maxPDU, 4 << 20, (4+8)<<20 + maxPDU},
		{"2KiB", 2048, 4 << 20, (4+8)<<20 + maxPDU},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSession(1, true, 1400, nil, nil)
			s.transportProtocol = common.StreamTransport
			s.forwardStateTo(sessionEstablished)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			inputDone := make(chan error, 1)
			go func() {
				inputDone <- s.runInputLoop(ctx)
			}()

			var accepted atomic.Int64
			stop := make(chan struct{})
			feederDone := make(chan struct{})
			go func() {
				defer close(feederDone)
				var seq uint32
				for {
					payload := make([]byte, tc.payloadSize)
					payload[0] = byte(seq)
					payload[len(payload)-1] = byte(seq >> 8)
					seg := &segment{
						metadata: &dataAckStruct{
							baseStruct: baseStruct{protocol: uint8(dataServerToClient)},
							sessionID:  s.id,
							seq:        seq,
							windowSize: uint16(segmentTreeCapacity),
							payloadLen: uint16(tc.payloadSize),
						},
						payload:   payload,
						transport: common.StreamTransport,
					}
					select {
					case s.recvChan <- seg:
						accepted.Add(1)
						seq++
					case <-stop:
						return
					case <-s.closedChan:
						return
					}
				}
			}()

			// Wait until receive-side backpressure makes the feeder stop making progress.
			deadline := time.After(10 * time.Second)
			last := int64(-1)
			for {
				cur := accepted.Load()
				if cur != last {
					last = cur
					time.Sleep(20 * time.Millisecond)
					continue
				}
				time.Sleep(150 * time.Millisecond)
				if accepted.Load() == last {
					break
				}
				select {
				case <-deadline:
					t.Fatal("timed out waiting for receive backpressure")
				default:
				}
			}
			close(stop)
			<-feederDone

			queueSegs := s.recvQueue.Len()
			queueBytes := 0
			s.recvQueue.Ascend(func(seg *segment) bool {
				queueBytes += len(seg.payload)
				return true
			})
			chanSegs := len(s.recvChan)
			chanBytes := chanSegs * tc.payloadSize
			totalBytes := queueBytes + chanBytes
			t.Logf("piece=%d: recvQueue=%d segments/%d bytes, recvChan=%d segments/%d bytes, total=%d bytes, accepted=%d",
				tc.payloadSize, queueSegs, queueBytes, chanSegs, chanBytes, totalBytes, accepted.Load())
			if queueBytes > tc.wantQueue {
				t.Errorf("recvQueue holds %d bytes (%d segments), want <= %d bytes", queueBytes, queueSegs, tc.wantQueue)
			}
			if totalBytes > tc.wantTotal {
				t.Errorf("session receive side holds %d bytes, want <= %d bytes", totalBytes, tc.wantTotal)
			}

			// Draining must return every accepted byte in order.
			wantBytes := int(accepted.Load()) * tc.payloadSize
			buf := make([]byte, tc.payloadSize)
			gotBytes := 0
			readDeadline := time.After(10 * time.Second)
			for gotBytes < wantBytes {
				n, err := s.Read(buf)
				if err != nil {
					t.Fatalf("Read() at %d/%d bytes failed: %v", gotBytes, wantBytes, err)
				}
				if n == 0 {
					select {
					case <-readDeadline:
						t.Fatalf("timed out draining: got %d/%d bytes", gotBytes, wantBytes)
					default:
					}
					continue
				}
				if gotBytes%tc.payloadSize == 0 {
					seq := uint32(gotBytes / tc.payloadSize)
					if buf[0] != byte(seq) || buf[len(buf)-1] != byte(seq>>8) {
						t.Fatalf("segment %d payload corrupted", seq)
					}
				}
				gotBytes += n
			}
			cancel()
			<-inputDone
			if err := s.Close(); err != nil {
				t.Fatalf("Close() failed: %v", err)
			}
		})
	}
}

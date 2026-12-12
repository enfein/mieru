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
	"net"
	"os"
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

func TestStreamUnderlayEventLoopTerminalTimeout(t *testing.T) {
	conn := &readErrorConn{readErr: terminalTimeoutError{}}
	underlay := &StreamUnderlay{
		baseUnderlay:       *newBaseUnderlay(true, 1400, nil),
		conn:               conn,
		sessionCleanTicker: time.NewTicker(time.Hour),
	}
	defer underlay.sessionCleanTicker.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	loopDone := make(chan error, 1)
	go func() {
		loopDone <- underlay.RunEventLoop(ctx)
	}()

	select {
	case err := <-loopDone:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("RunEventLoop() error = %v, want error wrapping net.ErrClosed", err)
		}
		if got := conn.readCalls.Load(); got != 1 {
			t.Errorf("Read() calls = %d, want 1; terminal timeouts must not be retried", got)
		}
		if !conn.closed.Load() {
			t.Error("RunEventLoop() did not close the connection")
		}
	case <-time.After(time.Second):
		// Stop a loop that incorrectly retries the terminal timeout.
		cancel()
		select {
		case <-loopDone:
		case <-time.After(time.Second):
			t.Error("RunEventLoop() did not stop after cancellation")
		}
		t.Fatalf("RunEventLoop() did not stop after terminal timeout; Read() calls = %d", conn.readCalls.Load())
	}
}

func TestStreamUnderlayReadDeadline(t *testing.T) {
	reader, writer := net.Pipe()
	defer reader.Close()
	defer writer.Close()
	underlay := &StreamUnderlay{conn: shortReadDeadlineConn{reader}}

	// With no data available, a read deadline lets the event loop retry.
	segment, err := underlay.readOneSegment()
	if segment != nil || err != nil {
		t.Fatalf("readOneSegment() = (%v, %v), want (nil, nil) so the event loop can retry", segment, err)
	}

	// A subsequent read must still report the peer closing the connection.
	if err := writer.Close(); err != nil {
		t.Fatalf("writer.Close() failed: %v", err)
	}
	segment, err = underlay.readOneSegment()
	if segment != nil {
		t.Errorf("readOneSegment() segment = %v, want nil", segment)
	}
	if !errors.Is(err, io.EOF) {
		t.Errorf("readOneSegment() error = %v, want error wrapping io.EOF", err)
	}
}

func TestStreamUnderlayTimeoutClassification(t *testing.T) {
	tests := []struct {
		name      string
		readErr   error
		readBytes int
		wantRetry bool
	}{
		{
			name:    "terminal timeout",
			readErr: terminalTimeoutError{},
		},
		{
			name:    "wrapped terminal timeout",
			readErr: &net.OpError{Op: "read", Net: "quic", Err: terminalTimeoutError{}},
		},
		{
			name:      "read deadline",
			readErr:   os.ErrDeadlineExceeded,
			wantRetry: true,
		},
		{
			name:      "wrapped read deadline",
			readErr:   &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded},
			wantRetry: true,
		},
		{
			// Retrying after consuming metadata would lose segment framing.
			name:      "partial metadata timeout",
			readErr:   os.ErrDeadlineExceeded,
			readBytes: 1,
		},
		{
			name:    "closed connection",
			readErr: net.ErrClosed,
		},
		{
			name:    "end of stream",
			readErr: io.EOF,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			conn := &readErrorConn{readErr: test.readErr, readBytes: test.readBytes}
			underlay := &StreamUnderlay{conn: conn}
			segment, err := underlay.readOneSegment()
			if segment != nil {
				t.Fatalf("readOneSegment() segment = %v, want nil", segment)
			}
			if test.wantRetry {
				if err != nil {
					t.Fatalf("readOneSegment() error = %v, want nil so the event loop can retry", err)
				}
				return
			}
			if !errors.Is(err, test.readErr) {
				t.Errorf("readOneSegment() error = %v, want error wrapping %v", err, test.readErr)
			}
			if got := stderror.GetErrorType(err); got != stderror.NETWORK_ERROR {
				t.Errorf("readOneSegment() error type = %v, want NETWORK_ERROR", got)
			}
		})
	}
}

// terminalTimeoutError models a transport timeout that also closes the
// connection.
type terminalTimeoutError struct{}

func (terminalTimeoutError) Error() string   { return "terminal transport timeout" }
func (terminalTimeoutError) Timeout() bool   { return true }
func (terminalTimeoutError) Temporary() bool { return false }
func (terminalTimeoutError) Unwrap() error   { return net.ErrClosed }

// readErrorConn returns a configured read result and records event-loop cleanup.
// Only Read, SetReadDeadline, and Close are supported; other methods are unused.
type readErrorConn struct {
	net.Conn
	readErr   error
	readBytes int
	readCalls atomic.Int64
	closed    atomic.Bool
}

func (c *readErrorConn) Read([]byte) (int, error) {
	c.readCalls.Add(1)
	return c.readBytes, c.readErr
}

func (c *readErrorConn) SetReadDeadline(time.Time) error { return nil }

func (c *readErrorConn) Close() error {
	c.closed.Store(true)
	return nil
}

// shortReadDeadlineConn exercises a real net.Conn deadline without waiting for
// the production read timeout. Zero deadlines still clear the timeout normally.
type shortReadDeadlineConn struct{ net.Conn }

func (c shortReadDeadlineConn) SetReadDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		deadline = time.Now().Add(100 * time.Millisecond)
	}
	return c.Conn.SetReadDeadline(deadline)
}

func TestTCPFragmentBounds(t *testing.T) {
	tests := []struct {
		name     string
		totalLen int
		cfgMin   int
		cfgMax   int
		wantMin  int
		wantMax  int
	}{
		{
			name:     "legacy_auto_72",
			totalLen: 72,
			cfgMin:   0,
			cfgMax:   0,
			wantMin:  9,
			wantMax:  36,
		},
		{
			name:     "legacy_auto_800",
			totalLen: 800,
			cfgMin:   0,
			cfgMax:   0,
			wantMin:  29,
			wantMax:  400,
		},
		{
			name:     "only_max_16_on_72",
			totalLen: 72,
			cfgMin:   0,
			cfgMax:   16,
			wantMin:  8,
			wantMax:  16,
		},
		{
			name:     "only_max_16_on_800",
			totalLen: 800,
			cfgMin:   0,
			cfgMax:   16,
			wantMin:  8,
			wantMax:  16,
		},
		{
			name:     "only_max_1_on_72",
			totalLen: 72,
			cfgMin:   0,
			cfgMax:   1,
			wantMin:  1,
			wantMax:  1,
		},
		{
			name:     "only_min_12_on_72",
			totalLen: 72,
			cfgMin:   12,
			cfgMax:   0,
			wantMin:  12,
			wantMax:  36,
		},
		{
			name:     "only_min_50_on_72",
			totalLen: 72,
			cfgMin:   50,
			cfgMax:   0,
			wantMin:  50,
			wantMax:  50,
		},
		{
			name:     "explicit_min_8_max_16",
			totalLen: 72,
			cfgMin:   8,
			cfgMax:   16,
			wantMin:  8,
			wantMax:  16,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gotMin, gotMax := tcpFragmentBounds(test.totalLen, test.cfgMin, test.cfgMax)
			if gotMin != test.wantMin || gotMax != test.wantMax {
				t.Errorf("tcpFragmentBounds(%d, %d, %d) = (%d, %d), want (%d, %d)",
					test.totalLen, test.cfgMin, test.cfgMax, gotMin, gotMax, test.wantMin, test.wantMax)
			}
		})
	}
}

func TestStreamUnderlayWriteFragmentation(t *testing.T) {
	tests := []struct {
		name            string
		dataLen         int
		pattern         *appctlpb.TrafficPattern
		wantMinWrites   int
		wantMaxWrites   int
		wantFirstMinLen int
		wantFirstMaxLen int
		wantNonFinalMax int
	}{
		{
			name:            "nil_pattern",
			dataLen:         72,
			pattern:         nil,
			wantMinWrites:   1,
			wantMaxWrites:   1,
			wantFirstMinLen: 72,
			wantFirstMaxLen: 72,
		},
		{
			name:    "disabled",
			dataLen: 72,
			pattern: &appctlpb.TrafficPattern{
				TcpFragment: &appctlpb.TCPFragment{
					Enable: proto.Bool(false),
				},
			},
			wantMinWrites:   1,
			wantMaxWrites:   1,
			wantFirstMinLen: 72,
			wantFirstMaxLen: 72,
		},
		{
			name:    "legacy_default_72_bytes",
			dataLen: 72,
			pattern: &appctlpb.TrafficPattern{
				TcpFragment: &appctlpb.TCPFragment{
					Enable: proto.Bool(true),
				},
			},
			wantMinWrites:   2,
			wantMaxWrites:   defaultMaxTCPFragments,
			wantFirstMinLen: 9,
			wantFirstMaxLen: 36,
			wantNonFinalMax: 36,
		},
		{
			name:    "bounded_two_fragments_on_72_bytes",
			dataLen: 72,
			pattern: &appctlpb.TrafficPattern{
				TcpFragment: &appctlpb.TCPFragment{
					Enable:       proto.Bool(true),
					MinLen:       proto.Int32(8),
					MaxLen:       proto.Int32(16),
					MaxFragments: proto.Int32(2),
				},
			},
			wantMinWrites:   2,
			wantMaxWrites:   2,
			wantFirstMinLen: 8,
			wantFirstMaxLen: 16,
			wantNonFinalMax: 16,
		},
		{
			name:    "bounded_two_fragments_on_800_bytes",
			dataLen: 800,
			pattern: &appctlpb.TrafficPattern{
				TcpFragment: &appctlpb.TCPFragment{
					Enable:       proto.Bool(true),
					MinLen:       proto.Int32(8),
					MaxLen:       proto.Int32(16),
					MaxFragments: proto.Int32(2),
				},
			},
			wantMinWrites:   2,
			wantMaxWrites:   2,
			wantFirstMinLen: 8,
			wantFirstMaxLen: 16,
			wantNonFinalMax: 16,
		},
		{
			name:    "only_max_len_16_on_72_bytes",
			dataLen: 72,
			pattern: &appctlpb.TrafficPattern{
				TcpFragment: &appctlpb.TCPFragment{
					Enable: proto.Bool(true),
					MaxLen: proto.Int32(16),
				},
			},
			wantMinWrites:   5,
			wantMaxWrites:   9,
			wantFirstMinLen: 8,
			wantFirstMaxLen: 16,
			wantNonFinalMax: 16,
		},
		{
			name:    "default_fragment_cap_prevents_packet_storm",
			dataLen: 1300,
			pattern: &appctlpb.TrafficPattern{
				TcpFragment: &appctlpb.TCPFragment{
					Enable: proto.Bool(true),
					MinLen: proto.Int32(1),
					MaxLen: proto.Int32(1),
				},
			},
			wantMinWrites:   defaultMaxTCPFragments,
			wantMaxWrites:   defaultMaxTCPFragments,
			wantFirstMinLen: 1,
			wantFirstMaxLen: 1,
			wantNonFinalMax: 1,
		},
		{
			name:    "min_len_exceeds_segment_size",
			dataLen: 72,
			pattern: &appctlpb.TrafficPattern{
				TcpFragment: &appctlpb.TCPFragment{
					Enable: proto.Bool(true),
					MinLen: proto.Int32(100),
					MaxLen: proto.Int32(120),
				},
			},
			wantMinWrites:   1,
			wantMaxWrites:   1,
			wantFirstMinLen: 72,
			wantFirstMaxLen: 72,
		},
		{
			name:    "single_byte_input",
			dataLen: 1,
			pattern: &appctlpb.TrafficPattern{
				TcpFragment: &appctlpb.TCPFragment{
					Enable: proto.Bool(true),
					MinLen: proto.Int32(1),
					MaxLen: proto.Int32(16),
				},
			},
			wantMinWrites:   1,
			wantMaxWrites:   1,
			wantFirstMinLen: 1,
			wantFirstMaxLen: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			data := make([]byte, test.dataLen)
			for i := 0; i < len(data); i++ {
				data[i] = byte(i)
			}

			for iter := 0; iter < 10; iter++ {
				raw := &fragmentRecordConn{}
				underlay := &StreamUnderlay{
					baseUnderlay: *newBaseUnderlay(true, 1400, test.pattern),
					conn:         raw,
				}
				if err := underlay.writeWithPossibleFragment(data, openSessionRequest, true); err != nil {
					t.Fatalf("writeWithPossibleFragment() failed: %v", err)
				}
				writes := raw.snapshot()
				if len(writes) < test.wantMinWrites || len(writes) > test.wantMaxWrites {
					t.Fatalf("Write() call count = %d, want in [%d, %d]", len(writes), test.wantMinWrites, test.wantMaxWrites)
				}
				if len(writes[0]) < test.wantFirstMinLen || len(writes[0]) > test.wantFirstMaxLen {
					t.Fatalf("first fragment len = %d, want in [%d, %d]", len(writes[0]), test.wantFirstMinLen, test.wantFirstMaxLen)
				}
				if test.wantNonFinalMax > 0 {
					for i := 0; i < len(writes)-1; i++ {
						if len(writes[i]) > test.wantNonFinalMax {
							t.Fatalf("fragment %d len = %d, exceeds max %d", i, len(writes[i]), test.wantNonFinalMax)
						}
					}
				}
				var reassembled []byte
				for _, chunk := range writes {
					if len(chunk) == 0 {
						t.Fatal("Write() called with empty chunk")
					}
					reassembled = append(reassembled, chunk...)
				}
				if !bytes.Equal(reassembled, data) {
					t.Fatalf("reassembled output length = %d, want exact %d-byte match", len(reassembled), len(data))
				}
			}
		})
	}
}

func TestStreamUnderlayFragmentTargetsAndRoundTrip(t *testing.T) {
	type segSpec struct {
		proto   protocolType
		payload []byte
	}
	sequence := []segSpec{
		{proto: openSessionRequest},
		{proto: ackClientToServer},
		{proto: dataClientToServer, payload: []byte("first application data segment")},
		{proto: dataClientToServer, payload: []byte("second application data segment")},
		{proto: openSessionRequest},
		{proto: closeSessionRequest},
	}

	tests := []struct {
		name           string
		target         appctlpb.TCPFragmentTarget
		wantFragmented []bool
	}{
		{
			name:           "target_session",
			target:         appctlpb.TCPFragmentTarget_TCP_FRAGMENT_TARGET_SESSION,
			wantFragmented: []bool{true, false, false, false, true, true},
		},
		{
			name:           "target_first_write",
			target:         appctlpb.TCPFragmentTarget_TCP_FRAGMENT_TARGET_FIRST_WRITE,
			wantFragmented: []bool{true, false, false, false, false, false},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			password := cipher.HashPassword([]byte("fragment-password"), []byte("user"))
			block, err := cipher.BlockCipherFromPassword(password, false)
			if err != nil {
				t.Fatalf("BlockCipherFromPassword() failed: %v", err)
			}
			block.SetBlockContext(cipher.BlockContext{UserName: "user"})

			left, right := net.Pipe()
			defer left.Close()
			defer right.Close()

			recorder := &fragmentRecordConn{Conn: left}
			zero := int32(0)
			pattern := &appctlpb.TrafficPattern{
				TcpFragment: &appctlpb.TCPFragment{
					Enable:       proto.Bool(true),
					Target:       test.target.Enum(),
					MinLen:       proto.Int32(8),
					MaxLen:       proto.Int32(16),
					MaxFragments: proto.Int32(2),
				},
				Padding: &appctlpb.PaddingPattern{
					MaxMiddlePaddingLen: &zero,
					MaxEndPaddingLen:    &zero,
				},
			}
			sender := &StreamUnderlay{
				baseUnderlay: *newBaseUnderlay(true, 1400, pattern),
				conn:         recorder,
				block:        block.Clone(),
			}
			receiver := &StreamUnderlay{
				baseUnderlay: *newBaseUnderlay(false, 1400, nil),
				conn:         right,
				serverUsers: testServerUserRegistry(
					userMap(makeTestUser("user", password)),
					false,
				),
			}

			for i, spec := range sequence {
				var seg *segment
				if isSessionProtocol(spec.proto) {
					seg = &segment{
						metadata: &sessionStruct{
							baseStruct: baseStruct{protocol: uint8(spec.proto)},
							sessionID:  uint32(i + 1),
							seq:        uint32(i),
							payloadLen: uint16(len(spec.payload)),
						},
						payload:   spec.payload,
						transport: common.StreamTransport,
					}
				} else {
					seg = &segment{
						metadata: &dataAckStruct{
							baseStruct: baseStruct{protocol: uint8(spec.proto)},
							sessionID:  1,
							seq:        uint32(i),
							windowSize: segmentTreeCapacity,
							payloadLen: uint16(len(spec.payload)),
						},
						payload:   spec.payload,
						transport: common.StreamTransport,
					}
				}

				beforeWrites := len(recorder.snapshot())
				writeDone := make(chan error, 1)
				go func() {
					writeDone <- sender.writeOneSegment(seg)
				}()
				received, err := receiver.readOneSegment()
				if err != nil {
					t.Fatalf("segment %d (%v) readOneSegment() failed: %v", i, spec.proto, err)
				}
				if err := <-writeDone; err != nil {
					t.Fatalf("segment %d (%v) writeOneSegment() failed: %v", i, spec.proto, err)
				}
				if received.Protocol() != spec.proto || !bytes.Equal(received.payload, spec.payload) {
					t.Fatalf("segment %d received (%v, %q), want (%v, %q)", i, received.Protocol(), received.payload, spec.proto, spec.payload)
				}

				allWrites := recorder.snapshot()
				segWrites := allWrites[beforeWrites:]
				wantWrites := 1
				if test.wantFragmented[i] {
					wantWrites = 2
				}
				if len(segWrites) != wantWrites {
					t.Errorf("segment %d (%v) Write() calls = %d, want %d", i, spec.proto, len(segWrites), wantWrites)
				}
				if test.wantFragmented[i] && (len(segWrites[0]) < 8 || len(segWrites[0]) > 16) {
					t.Errorf("segment %d (%v) first fragment len = %d, want in [8, 16]", i, spec.proto, len(segWrites[0]))
				}
			}
		})
	}
}

type fragmentRecordConn struct {
	net.Conn
	mu     sync.Mutex
	writes [][]byte
}

func (c *fragmentRecordConn) Write(p []byte) (int, error) {
	cp := append([]byte(nil), p...)
	c.mu.Lock()
	c.writes = append(c.writes, cp)
	c.mu.Unlock()
	if c.Conn != nil {
		return c.Conn.Write(p)
	}
	return len(p), nil
}

func (c *fragmentRecordConn) snapshot() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([][]byte, len(c.writes))
	copy(out, c.writes)
	return out
}

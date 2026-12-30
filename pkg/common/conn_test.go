// Copyright (C) 2022  mieru authors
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

package common

import (
	"bytes"
	crand "crypto/rand"
	"errors"
	"io"
	mrand "math/rand"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/enfein/mieru/v3/pkg/stderror"
)

func TestWriteTimeoutConnStopsBlockedWrite(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()

	timeout := 10 * time.Millisecond
	wrapped := NewWriteTimeoutConn(conn, timeout)
	started := time.Now()
	_, err := wrapped.Write([]byte("blocked"))
	if err == nil {
		t.Fatal("Write() succeeded while the peer was not reading")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("Write() error = %v, want a timeout", err)
	}
	if elapsed := time.Since(started); elapsed < timeout {
		t.Fatalf("Write() returned after %v, before timeout %v", elapsed, timeout)
	}
}

func TestIdleTrackingConnActivity(t *testing.T) {
	for _, test := range []struct {
		name  string
		write bool
		n     int
		err   error
	}{
		{name: "read", n: 1},
		{name: "write", write: true, n: 1},
		{name: "partial read with error", n: 1, err: io.EOF},
		{name: "partial write with error", write: true, n: 1, err: io.ErrClosedPipe},
		{name: "empty read"},
		{name: "empty write", write: true},
		{name: "read deadline", err: os.ErrDeadlineExceeded},
		{name: "write deadline", write: true, err: os.ErrDeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := &idleResultConn{n: test.n, err: test.err}
			conn := NewIdleTrackingConn(raw)
			created := conn.lastActivity
			conn.clock.SetTime(created)
			conn.clock.Advance(10 * time.Minute)
			var n int
			var err error
			if test.write {
				n, err = conn.Write(make([]byte, 2))
			} else {
				n, err = conn.Read(make([]byte, 2))
			}
			if n != test.n || !errors.Is(err, test.err) {
				t.Fatalf("I/O = (%d, %v), want (%d, %v)", n, err, test.n, test.err)
			}
			wantRead, wantWritten := int64(test.n), int64(0)
			if test.write {
				wantRead, wantWritten = 0, int64(test.n)
			}
			if read, written := conn.ByteCounts(); read != wantRead || written != wantWritten {
				t.Fatalf("ByteCounts() = (%d, %d), want (%d, %d)", read, written, wantRead, wantWritten)
			}
			wantActivity := created
			if test.n > 0 {
				wantActivity = conn.clock.Now()
			}
			if !conn.lastActivity.Equal(wantActivity) {
				t.Fatalf("lastActivity = %v, want %v", conn.lastActivity, wantActivity)
			}
			wantClosed := test.n == 0
			if got := conn.CloseIfIdle(5 * time.Minute); got != wantClosed || raw.closed != wantClosed {
				t.Fatalf("CloseIfIdle() = %v, closed = %v, want %v", got, raw.closed, wantClosed)
			}
		})
	}
}

func TestReadAllAndDiscard(t *testing.T) {
	n := mrand.Int63n(1024*1024) + 1
	buf := bytes.NewBuffer(make([]byte, n))
	if _, err := io.CopyN(buf, crand.Reader, n); err != nil {
		t.Fatalf("Generating random data failed: %v", err)
	}

	ReadAllAndDiscard(buf)

	if buf.Len() != 0 {
		t.Errorf("buf.Len() = %d, want 0", buf.Len())
	}
}

type idleResultConn struct {
	net.Conn
	n      int
	err    error
	closed bool
}

func (c *idleResultConn) Read([]byte) (int, error)  { return c.n, c.err }
func (c *idleResultConn) Write([]byte) (int, error) { return c.n, c.err }
func (c *idleResultConn) Close() error {
	c.closed = true
	return nil
}

type unwrapOnlyConn struct {
	net.Conn
}

func (c *unwrapOnlyConn) Unwrap() net.Conn {
	return c.Conn
}

func newLoopbackTCPPair(t *testing.T) (client, server *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	defer ln.Close()

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		c, acceptErr := ln.Accept()
		accepted <- acceptResult{conn: c, err: acceptErr}
	}()

	c, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("net.DialTimeout failed: %v", err)
	}
	res := <-accepted
	if res.err != nil {
		c.Close()
		t.Fatalf("ln.Accept failed: %v", res.err)
	}
	return c.(*net.TCPConn), res.conn.(*net.TCPConn)
}

func TestSyscallConnUnwrapping(t *testing.T) {
	client, server := newLoopbackTCPPair(t)
	defer client.Close()
	defer server.Close()

	tests := []struct {
		name    string
		conn    net.Conn
		wantOK  bool
		wantErr error
	}{
		{
			name:   "IdleTrackingConn wrapping TCPConn",
			conn:   NewIdleTrackingConn(server),
			wantOK: true,
		},
		{
			name:   "writeTimeoutConn wrapping TCPConn",
			conn:   NewWriteTimeoutConn(server, time.Second),
			wantOK: true,
		},
		{
			name:   "nested writeTimeoutConn and IdleTrackingConn",
			conn:   NewWriteTimeoutConn(NewIdleTrackingConn(server), time.Second),
			wantOK: true,
		},
		{
			name:   "IdleTrackingConn wrapping custom Unwrap conn",
			conn:   NewIdleTrackingConn(&unwrapOnlyConn{Conn: server}),
			wantOK: true,
		},
		{
			name:    "IdleTrackingConn wrapping non-syscall conn",
			conn:    NewIdleTrackingConn(&idleResultConn{}),
			wantErr: stderror.ErrUnsupported,
		},
		{
			name:    "writeTimeoutConn wrapping non-syscall conn",
			conn:    NewWriteTimeoutConn(&idleResultConn{}, time.Second),
			wantErr: stderror.ErrUnsupported,
		},
		{
			name:    "IdleTrackingConn with nil inner conn",
			conn:    &IdleTrackingConn{},
			wantErr: stderror.ErrNullPointer,
		},
		{
			name:    "nil IdleTrackingConn receiver",
			conn:    (*IdleTrackingConn)(nil),
			wantErr: stderror.ErrNullPointer,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sc, ok := tc.conn.(syscall.Conn)
			if !ok {
				t.Fatalf("%T does not implement syscall.Conn", tc.conn)
			}
			raw, err := sc.SyscallConn()
			if tc.wantOK {
				if err != nil {
					t.Fatalf("SyscallConn() error = %v, want nil", err)
				}
				if raw == nil {
					t.Fatal("SyscallConn() returned nil RawConn")
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("SyscallConn() error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestDrainConnNonBlockingIdleAndEdgeCases(t *testing.T) {
	if got := DrainConnNonBlocking(nil, make([]byte, 64)); got != 0 {
		t.Fatalf("DrainConnNonBlocking(nil) = %d, want 0", got)
	}

	pipeA, pipeB := net.Pipe()
	defer pipeA.Close()
	defer pipeB.Close()
	if got := DrainConnNonBlocking(pipeA, make([]byte, 64)); got != 0 {
		t.Fatalf("DrainConnNonBlocking(pipe) = %d, want 0", got)
	}

	client, server := newLoopbackTCPPair(t)
	defer client.Close()
	defer server.Close()

	wrapped := NewIdleTrackingConn(server)
	done := make(chan int64, 1)
	go func() {
		done <- DrainConnNonBlocking(wrapped, make([]byte, 4096))
	}()
	select {
	case got := <-done:
		if got != 0 {
			t.Fatalf("DrainConnNonBlocking(idle) = %d, want 0", got)
		}
	case <-time.After(time.Second):
		t.Fatal("DrainConnNonBlocking blocked on idle TCP socket")
	}
}

func TestDrainConnNonBlockingUnreadEmitsFIN(t *testing.T) {
	for _, tc := range []struct {
		name        string
		scratchSize int
	}{
		{name: "with 4KiB scratch", scratchSize: 4096},
		{name: "with nil scratch fallback", scratchSize: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := newLoopbackTCPPair(t)
			defer client.Close()

			wrapped := NewIdleTrackingConn(server)
			defer wrapped.Close()

			// Expire Go's internal/poll read deadline before data arrives to verify
			// DrainConnNonBlocking bypasses deadline checks via SyscallConn().Control.
			if err := wrapped.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
				t.Fatalf("SetReadDeadline failed: %v", err)
			}

			const payloadSize = 64 * 1024
			payload := make([]byte, payloadSize)
			for i := range payload {
				payload[i] = byte(i)
			}
			// Keep client write half open (do NOT call CloseWrite) so unread bytes
			// in server's sk_rcvbuf would trigger TCP RST on Close() if not drained.
			if _, err := client.Write(payload); err != nil {
				t.Fatalf("client.Write failed: %v", err)
			}

			// Confirm ordinary net.Conn.Read fails immediately with timeout despite
			// unread kernel bytes.
			var probe [16]byte
			if _, err := wrapped.Read(probe[:]); !stderror.IsTimeout(err) {
				t.Fatalf("wrapped.Read() error = %v, want timeout", err)
			}

			var scratch []byte
			if tc.scratchSize > 0 {
				scratch = make([]byte, tc.scratchSize)
			}

			// Wait for loopback kernel delivery and drain all unread bytes non-blockingly.
			deadline := time.Now().Add(2 * time.Second)
			var totalDrained int64
			for totalDrained < payloadSize && time.Now().Before(deadline) {
				n := DrainConnNonBlocking(wrapped, scratch)
				if n == 0 {
					time.Sleep(time.Millisecond)
					continue
				}
				totalDrained += n
			}
			if totalDrained != payloadSize {
				t.Fatalf("totalDrained = %d, want %d", totalDrained, payloadSize)
			}

			// Draining again once empty must return 0 immediately without blocking.
			if extra := DrainConnNonBlocking(wrapped, scratch); extra != 0 {
				t.Fatalf("second DrainConnNonBlocking() = %d, want 0", extra)
			}

			if err := wrapped.Close(); err != nil {
				t.Fatalf("wrapped.Close() failed: %v", err)
			}

			// Client must observe a clean TCP FIN (io.EOF), never TCP RST (ECONNRESET).
			if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatalf("client.SetReadDeadline failed: %v", err)
			}
			var buf [16]byte
			n, err := client.Read(buf[:])
			if n != 0 || !errors.Is(err, io.EOF) {
				t.Fatalf("client.Read() = (%d, %v), want (0, io.EOF) from clean TCP FIN", n, err)
			}
		})
	}
}

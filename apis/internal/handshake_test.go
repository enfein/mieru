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

package internal_test

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/enfein/mieru/v3/apis/constant"
	"github.com/enfein/mieru/v3/apis/internal"
	"github.com/enfein/mieru/v3/apis/model"
	"github.com/enfein/mieru/v3/internal/testtool"
	"github.com/enfein/mieru/v3/pkg/stderror"
)

type handshakeTestConn struct {
	net.Conn
	timeoutNotified atomic.Int32
	writeCalled     atomic.Int32
}

func (c *handshakeTestConn) Write(p []byte) (int, error) {
	c.writeCalled.Add(1)
	return c.Conn.Write(p)
}

func (c *handshakeTestConn) OnHandshakeTimeout() {
	c.timeoutNotified.Add(1)
}

func testDestination() model.NetAddrSpec {
	return model.NetAddrSpec{
		AddrSpec: model.AddrSpec{
			FQDN: "example.com",
			Port: 443,
		},
		Net: "tcp",
	}
}

func TestPostDialHandshake(t *testing.T) {
	tests := []struct {
		name               string
		setupCtx           func() (context.Context, context.CancelFunc)
		serverBehavior     func(t *testing.T, serverConn net.Conn)
		wantErr            error
		wantAnyErr         bool
		wantTimeoutNotify  int32
		wantWriteCountZero bool
	}{
		{
			name: "success",
			setupCtx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 2*time.Second)
			},
			serverBehavior: func(t *testing.T, serverConn net.Conn) {
				var req model.Request
				if err := req.ReadFromSocks5(serverConn); err != nil {
					t.Errorf("ReadFromSocks5() failed: %v", err)
					return
				}
				reply := []byte{constant.Socks5Version, constant.Socks5ReplySuccess, 0, constant.Socks5IPv4Address, 0, 0, 0, 0, 0, 0}
				if _, err := serverConn.Write(reply); err != nil {
					t.Errorf("Write() failed: %v", err)
				}
			},
			wantTimeoutNotify: 0,
		},
		{
			name: "already_canceled_context",
			setupCtx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			wantErr:            context.Canceled,
			wantTimeoutNotify:  0,
			wantWriteCountZero: true,
		},
		{
			name: "already_expired_context",
			setupCtx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
			wantErr:            context.DeadlineExceeded,
			wantTimeoutNotify:  0,
			wantWriteCountZero: true,
		},
		{
			name: "context_deadline_exceeded_waiting_for_response",
			setupCtx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 80*time.Millisecond)
			},
			serverBehavior: func(t *testing.T, serverConn net.Conn) {
				var req model.Request
				_ = req.ReadFromSocks5(serverConn)
				// Never write a response so the client handshake times out.
			},
			wantErr:           context.DeadlineExceeded,
			wantTimeoutNotify: 1,
		},
		{
			name: "context_canceled_waiting_for_response",
			setupCtx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				go func() {
					time.Sleep(60 * time.Millisecond)
					cancel()
				}()
				return ctx, cancel
			},
			serverBehavior: func(t *testing.T, serverConn net.Conn) {
				var req model.Request
				_ = req.ReadFromSocks5(serverConn)
				// Wait without responding until caller cancels ctx.
			},
			wantErr:           context.Canceled,
			wantTimeoutNotify: 0,
		},
		{
			name: "socks5_error_reply",
			setupCtx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 2*time.Second)
			},
			serverBehavior: func(t *testing.T, serverConn net.Conn) {
				var req model.Request
				if err := req.ReadFromSocks5(serverConn); err != nil {
					t.Errorf("ReadFromSocks5() failed: %v", err)
					return
				}
				reply := []byte{constant.Socks5Version, constant.Socks5ReplyConnectionRefused, 0, constant.Socks5IPv4Address, 0, 0, 0, 0, 0, 0}
				if _, err := serverConn.Write(reply); err != nil {
					t.Errorf("Write() failed: %v", err)
				}
			},
			wantAnyErr:        true,
			wantTimeoutNotify: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawClient, serverConn := testtool.BufPipe()
			defer rawClient.Close()
			defer serverConn.Close()

			clientConn := &handshakeTestConn{Conn: rawClient}
			if tc.serverBehavior != nil {
				go tc.serverBehavior(t, serverConn)
			}

			ctx, cancel := tc.setupCtx()
			defer cancel()

			start := time.Now()
			resp, err := internal.PostDialHandshake(ctx, clientConn, testDestination())
			elapsed := time.Since(start)

			if elapsed > 2*time.Second {
				t.Fatalf("PostDialHandshake() took %v, expected prompt completion", elapsed)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("PostDialHandshake() err = %v, want %v", err, tc.wantErr)
				}
			} else if tc.wantAnyErr {
				if err == nil {
					t.Fatal("PostDialHandshake() err = nil, want error")
				}
			} else {
				if err != nil {
					t.Fatalf("PostDialHandshake() unexpected err = %v", err)
				}
				if resp == nil || resp.Reply != constant.Socks5ReplySuccess {
					t.Fatalf("PostDialHandshake() resp = %v, want success reply", resp)
				}
			}

			if got := clientConn.timeoutNotified.Load(); got != tc.wantTimeoutNotify {
				t.Fatalf("OnHandshakeTimeout() called %d times, want %d", got, tc.wantTimeoutNotify)
			}
			if tc.wantWriteCountZero && clientConn.writeCalled.Load() != 0 {
				t.Fatalf("Write() called %d times, want 0", clientConn.writeCalled.Load())
			}
		})
	}
}

func TestPostDialHandshakeContextTimeoutOnBlockedWrite(t *testing.T) {
	// net.Pipe() blocks Write until the peer reads.
	rawClient, serverConn := net.Pipe()
	defer rawClient.Close()
	defer serverConn.Close()

	clientConn := &handshakeTestConn{Conn: rawClient}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := internal.PostDialHandshake(ctx, clientConn, testDestination())
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PostDialHandshake() err = %v, want context.DeadlineExceeded", err)
	}
	if !stderror.IsTimeout(err) {
		t.Fatalf("stderror.IsTimeout(%v) = false, want true", err)
	}
	if elapsed > time.Second {
		t.Fatalf("PostDialHandshake() took %v, want < 1s", elapsed)
	}
	if got := clientConn.timeoutNotified.Load(); got != 1 {
		t.Fatalf("OnHandshakeTimeout() called %d times, want 1", got)
	}
}

type eofAfterContextDoneConn struct {
	*handshakeTestConn
	ctx context.Context
}

func (c *eofAfterContextDoneConn) Read(p []byte) (int, error) {
	<-c.ctx.Done()
	return 0, io.EOF
}

func TestPostDialHandshakeNonTimeoutErrorWithExpiredContext(t *testing.T) {
	rawClient, serverConn := testtool.BufPipe()
	defer rawClient.Close()
	defer serverConn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	base := &handshakeTestConn{Conn: rawClient}
	conn := &eofAfterContextDoneConn{
		handshakeTestConn: base,
		ctx:               ctx,
	}

	_, err := internal.PostDialHandshake(ctx, conn, testDestination())
	if !errors.Is(err, io.EOF) {
		t.Fatalf("PostDialHandshake() err = %v, want io.EOF", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PostDialHandshake() err = %v, should not wrap context.DeadlineExceeded", err)
	}
	if got := base.timeoutNotified.Load(); got != 0 {
		t.Fatalf("OnHandshakeTimeout() called %d times, want 0", got)
	}
}

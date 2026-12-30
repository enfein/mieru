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
// along with this program.  If not, see <https://www.gnu.org/licenses/>

package protocol

import (
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/metrics"
	"github.com/enfein/mieru/v3/pkg/stderror"
)

func newTestUnderlayForRegistration(t *testing.T, proto common.TransportProtocol, isClient bool) (Underlay, *baseUnderlay, net.Addr, func()) {
	t.Helper()
	switch proto {
	case common.StreamTransport:
		c1, c2 := net.Pipe()
		ticker := time.NewTicker(sessionCleanInterval)
		u := &StreamUnderlay{
			baseUnderlay:       *newBaseUnderlay(isClient, 1400, nil),
			conn:               c1,
			sessionCleanTicker: ticker,
		}
		cleanup := func() {
			ticker.Stop()
			_ = c1.Close()
			_ = c2.Close()
		}
		return u, &u.baseUnderlay, nil, cleanup
	case common.PacketTransport:
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.ListenPacket() failed: %v", err)
		}
		ticker := time.NewTicker(sessionCleanInterval)
		u := &PacketUnderlay{
			baseUnderlay:       *newBaseUnderlay(isClient, 1400, nil),
			conn:               pc,
			sessionCleanTicker: ticker,
		}
		var remoteAddr net.Addr
		if !isClient {
			remoteAddr = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321}
		} else {
			u.serverAddr = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321}
		}
		cleanup := func() {
			ticker.Stop()
			_ = pc.Close()
		}
		return u, &u.baseUnderlay, remoteAddr, cleanup
	default:
		t.Fatalf("unsupported transport protocol %v", proto)
		return nil, nil, nil, nil
	}
}

func assertWaitGroupBalanced(t *testing.T, s *Session) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("session %d WaitGroup did not return; counter is unbalanced", s.id)
	}
}

func assertSessionUnattached(t *testing.T, s *Session) {
	t.Helper()
	assertWaitGroupBalanced(t, s)
	if s.conn != nil {
		t.Fatalf("session %d conn = %v, want nil", s.id, s.conn)
	}
	if s.remoteAddr != nil {
		t.Fatalf("session %d remoteAddr = %v, want nil", s.id, s.remoteAddr)
	}
	if s.transportProtocol != common.UnknownTransport {
		t.Fatalf("session %d transportProtocol = %v, want %v", s.id, s.transportProtocol, common.UnknownTransport)
	}
	if !s.isState(sessionInit) {
		t.Fatalf("session %d state = %v, want %v", s.id, sessionState(s.state.Load()), sessionInit)
	}
	if s.isReady() {
		t.Fatalf("session %d ready channel was unexpectedly closed", s.id)
	}
}

func TestUnderlayAddSessionCoordinatedWithClose(t *testing.T) {
	tests := []struct {
		name     string
		proto    common.TransportProtocol
		isClient bool
	}{
		{name: "stream client", proto: common.StreamTransport, isClient: true},
		{name: "stream server", proto: common.StreamTransport, isClient: false},
		{name: "packet client", proto: common.PacketTransport, isClient: true},
		{name: "packet server", proto: common.PacketTransport, isClient: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			beforeEst := metrics.CurrEstablished.Load()
			u, base, remoteAddr, cleanup := newTestUnderlayForRegistration(t, tc.proto, tc.isClient)
			defer cleanup()

			published := make(chan struct{})
			allowWorkers := make(chan struct{})
			base.onSessionPublished = func() {
				close(published)
				<-allowWorkers
			}

			s := NewSession(101, tc.isClient, 1400, nil, nil)
			addErrCh := make(chan error, 1)
			go func() {
				addErrCh <- u.AddSession(s, remoteAddr)
			}()

			select {
			case <-published:
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for session to be published")
			}

			// Concurrent SessionInfos read while AddSession is paused after publication.
			if infos := u.SessionInfos(); len(infos) != 1 {
				t.Fatalf("SessionInfos() len = %d, want 1", len(infos))
			}

			closeErrCh := make(chan error, 1)
			go func() {
				closeErrCh <- u.Close()
			}()

			// Close must observe the published session and close it, then wait for workers.
			select {
			case <-s.closedChan:
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for Close() to close published session")
			}

			select {
			case err := <-closeErrCh:
				t.Fatalf("Close() returned early (%v) before session workers started", err)
			case <-time.After(20 * time.Millisecond):
			}

			close(allowWorkers)

			select {
			case err := <-addErrCh:
				if err != nil {
					t.Fatalf("AddSession() failed: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for AddSession() to return")
			}

			select {
			case err := <-closeErrCh:
				if err != nil {
					t.Fatalf("Close() failed: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for Close() to return")
			}

			if !s.isClosed() {
				t.Fatalf("session is not closed after Close()")
			}
			if !s.isReady() {
				t.Fatalf("session ready channel was not closed")
			}
			assertWaitGroupBalanced(t, s)
			if got := metrics.CurrEstablished.Load(); got != beforeEst {
				t.Fatalf("CurrEstablished = %d, want %d", got, beforeEst)
			}
		})
	}
}

func TestUnderlayAddSessionConcurrentCloseRace(t *testing.T) {
	tests := []struct {
		name  string
		proto common.TransportProtocol
	}{
		{name: "stream", proto: common.StreamTransport},
		{name: "packet", proto: common.PacketTransport},
	}

	const iterations = 64
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			beforeEst := metrics.CurrEstablished.Load()
			for i := 0; i < iterations; i++ {
				u, base, remoteAddr, cleanup := newTestUnderlayForRegistration(t, tc.proto, true)
				s := NewSession(uint32(i+1), true, 1400, nil, nil)

				start := make(chan struct{})
				var addErr, closeErr error
				var wg sync.WaitGroup
				wg.Add(3)
				go func() {
					defer wg.Done()
					<-start
					addErr = u.AddSession(s, remoteAddr)
				}()
				go func() {
					defer wg.Done()
					<-start
					closeErr = u.Close()
				}()
				go func() {
					defer wg.Done()
					<-start
					_ = u.SessionInfos()
				}()

				close(start)
				wg.Wait()
				cleanup()

				if closeErr != nil {
					t.Fatalf("iter %d: Close() failed: %v", i, closeErr)
				}
				if addErr == nil {
					if !s.isClosed() {
						t.Fatalf("iter %d: accepted session is not closed after Close()", i)
					}
					if s.conn != u {
						t.Fatalf("iter %d: session conn = %v, want %v", i, s.conn, u)
					}
					if s.transportProtocol != tc.proto {
						t.Fatalf("iter %d: session transportProtocol = %v, want %v", i, s.transportProtocol, tc.proto)
					}
					assertWaitGroupBalanced(t, s)
				} else {
					if !errors.Is(addErr, io.ErrClosedPipe) {
						t.Fatalf("iter %d: AddSession() error = %v, want %v", i, addErr, io.ErrClosedPipe)
					}
					assertSessionUnattached(t, s)
					if _, ok := base.sessionMap.Load(s.id); ok {
						t.Fatalf("iter %d: rejected session %d remained in sessionMap", i, s.id)
					}
				}
			}
			if got := metrics.CurrEstablished.Load(); got != beforeEst {
				t.Fatalf("CurrEstablished = %d, want %d", got, beforeEst)
			}
		})
	}
}

func TestUnderlayAddSessionFailurePaths(t *testing.T) {
	protos := []struct {
		name  string
		proto common.TransportProtocol
	}{
		{name: "stream", proto: common.StreamTransport},
		{name: "packet", proto: common.PacketTransport},
	}

	for _, protoCase := range protos {
		t.Run(protoCase.name, func(t *testing.T) {
			t.Run("validation errors", func(t *testing.T) {
				tests := []struct {
					name            string
					underlayClient  bool
					session         func() *Session
					wantErrIs       error
					checkUnattached bool
				}{
					{
						name:           "nil session",
						underlayClient: true,
						session:        func() *Session { return nil },
						wantErrIs:      stderror.ErrNullPointer,
					},
					{
						name:            "zero session ID",
						underlayClient:  true,
						session:         func() *Session { return NewSession(0, true, 1400, nil, nil) },
						checkUnattached: true,
					},
					{
						name:            "server session on client underlay",
						underlayClient:  true,
						session:         func() *Session { return NewSession(1, false, 1400, nil, nil) },
						checkUnattached: true,
					},
					{
						name:            "client session on server underlay",
						underlayClient:  false,
						session:         func() *Session { return NewSession(1, true, 1400, nil, nil) },
						checkUnattached: true,
					},
				}

				for _, tc := range tests {
					t.Run(tc.name, func(t *testing.T) {
						beforeEst := metrics.CurrEstablished.Load()
						u, _, remoteAddr, cleanup := newTestUnderlayForRegistration(t, protoCase.proto, tc.underlayClient)
						defer cleanup()

						s := tc.session()
						err := u.AddSession(s, remoteAddr)
						if err == nil {
							t.Fatalf("AddSession() = nil, want error")
						}
						if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
							t.Fatalf("AddSession() error = %v, want %v", err, tc.wantErrIs)
						}
						if tc.checkUnattached {
							assertSessionUnattached(t, s)
						}
						if u.SessionCount() != 0 {
							t.Fatalf("SessionCount() = %d, want 0", u.SessionCount())
						}
						if err := u.Close(); err != nil {
							t.Fatalf("Close() failed: %v", err)
						}
						if got := metrics.CurrEstablished.Load(); got != beforeEst {
							t.Fatalf("CurrEstablished = %d, want %d", got, beforeEst)
						}
					})
				}
			})

			t.Run("duplicate session ID and re-adding attached session", func(t *testing.T) {
				beforeEst := metrics.CurrEstablished.Load()
				u, base, remoteAddr, cleanup := newTestUnderlayForRegistration(t, protoCase.proto, true)
				defer cleanup()

				orig := NewSession(42, true, 1400, nil, nil)
				if err := u.AddSession(orig, remoteAddr); err != nil {
					t.Fatalf("initial AddSession() failed: %v", err)
				}

				// Adding a distinct session with a duplicate ID must fail cleanly and roll back.
				dup := NewSession(42, true, 1400, nil, nil)
				if err := u.AddSession(dup, remoteAddr); !errors.Is(err, stderror.ErrAlreadyExist) {
					t.Fatalf("duplicate ID AddSession() error = %v, want %v", err, stderror.ErrAlreadyExist)
				}
				assertSessionUnattached(t, dup)

				// Re-adding the same already-attached session must fail without corrupting it.
				if err := u.AddSession(orig, remoteAddr); err == nil {
					t.Fatalf("re-adding attached session succeeded, want error")
				}

				stored, ok := base.sessionMap.Load(orig.id)
				if !ok || stored.(*Session) != orig {
					t.Fatalf("sessionMap[%d] = %v, want original session", orig.id, stored)
				}
				if u.SessionCount() != 1 {
					t.Fatalf("SessionCount() = %d, want 1", u.SessionCount())
				}

				if err := u.Close(); err != nil {
					t.Fatalf("Close() failed: %v", err)
				}
				if !orig.isClosed() {
					t.Fatalf("original session was not closed by Close()")
				}
				assertWaitGroupBalanced(t, orig)
				if got := metrics.CurrEstablished.Load(); got != beforeEst {
					t.Fatalf("CurrEstablished = %d, want %d", got, beforeEst)
				}
			})

			t.Run("closed underlay rejects new session", func(t *testing.T) {
				beforeEst := metrics.CurrEstablished.Load()
				u, base, remoteAddr, cleanup := newTestUnderlayForRegistration(t, protoCase.proto, true)
				defer cleanup()

				if err := u.Close(); err != nil {
					t.Fatalf("Close() failed: %v", err)
				}

				s := NewSession(99, true, 1400, nil, nil)
				if err := u.AddSession(s, remoteAddr); !errors.Is(err, io.ErrClosedPipe) {
					t.Fatalf("AddSession() on closed underlay error = %v, want %v", err, io.ErrClosedPipe)
				}
				assertSessionUnattached(t, s)
				if _, ok := base.sessionMap.Load(s.id); ok {
					t.Fatalf("session %d was published into closed underlay", s.id)
				}
				if got := metrics.CurrEstablished.Load(); got != beforeEst {
					t.Fatalf("CurrEstablished = %d, want %d", got, beforeEst)
				}
			})
		})
	}
}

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
	"errors"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/enfein/mieru/v3/pkg/stderror"
)

func newTestUnderlays(t *testing.T) map[string]func() Underlay {
	t.Helper()
	return map[string]func() Underlay{
		"stream": func() Underlay {
			conn, peer := net.Pipe()
			t.Cleanup(func() {
				conn.Close()
				peer.Close()
			})
			return &StreamUnderlay{
				baseUnderlay:       *newBaseUnderlay(true, 1400, nil),
				conn:               conn,
				sessionCleanTicker: time.NewTicker(time.Hour),
			}
		},
		"packet": func() Underlay {
			conn, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("net.ListenPacket() failed: %v", err)
			}
			t.Cleanup(func() { conn.Close() })
			return &PacketUnderlay{
				baseUnderlay:       *newBaseUnderlay(true, 1400, nil),
				conn:               conn,
				sessionCleanTicker: time.NewTicker(time.Hour),
			}
		},
	}
}

// Close must wait for the workers of a session that is being added.
// The race detector reports a session that is visible before it is complete.
func TestUnderlayCloseWhileAddingSession(t *testing.T) {
	for name, newUnderlay := range newTestUnderlays(t) {
		t.Run(name, func(t *testing.T) {
			for i := 0; i < 50; i++ {
				underlay := newUnderlay()
				session := NewSession(1, true, 1400, nil, nil)
				added := make(chan error, 1)
				go func() {
					added <- underlay.AddSession(session, nil)
				}()
				for underlay.SessionCount() == 0 {
					runtime.Gosched()
				}
				if err := underlay.Close(); err != nil {
					t.Fatalf("Close() failed: %v", err)
				}
				if err := <-added; err != nil {
					t.Fatalf("AddSession() failed: %v", err)
				}
			}
		})
	}
}

func TestUnderlayRejectsDuplicateSessionID(t *testing.T) {
	for name, newUnderlay := range newTestUnderlays(t) {
		t.Run(name, func(t *testing.T) {
			underlay := newUnderlay()
			defer underlay.Close()
			if err := underlay.AddSession(NewSession(1, true, 1400, nil, nil), nil); err != nil {
				t.Fatalf("AddSession() failed: %v", err)
			}

			duplicate := NewSession(1, true, 1400, nil, nil)
			if err := underlay.AddSession(duplicate, nil); !errors.Is(err, stderror.ErrAlreadyExist) {
				t.Fatalf("AddSession() = %v, want %v", err, stderror.ErrAlreadyExist)
			}
			if duplicate.conn != nil {
				t.Errorf("rejected session is still connected to the underlay")
			}
			if underlay.SessionCount() != 1 {
				t.Errorf("SessionCount() = %d, want 1", underlay.SessionCount())
			}

			// There are no workers to wait for.
			done := make(chan struct{})
			go func() {
				duplicate.wg.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Errorf("rejected session is still waiting for its workers")
			}
		})
	}
}

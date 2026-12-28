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
	"net"
	"testing"

	"github.com/enfein/mieru/v3/pkg/cipher"
	"github.com/enfein/mieru/v3/pkg/common"
)

// A client doesn't consult the replay cache, so what it receives must not be
// recorded. Otherwise a long download fills the cache in the client process.
func TestClientDoesNotFillReplayCache(t *testing.T) {
	const segments = 8
	payload := []byte("replay cache test payload")
	newBlock := func(t *testing.T, stateless bool) cipher.BlockCipher {
		t.Helper()
		block, err := cipher.BlockCipherFromPassword([]byte(t.Name()), stateless)
		if err != nil {
			t.Fatalf("BlockCipherFromPassword() failed: %v", err)
		}
		block.SetBlockContext(cipher.BlockContext{UserName: "user"})
		return block
	}

	t.Run("stream", func(t *testing.T) {
		block := newBlock(t, false)
		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()
		client := &StreamUnderlay{baseUnderlay: *newBaseUnderlay(true, 1400, nil), conn: clientConn, block: block.Clone()}
		sender := &StreamUnderlay{baseUnderlay: *newBaseUnderlay(true, 1400, nil), conn: serverConn, block: block.Clone()}
		sendErr := make(chan error, 1)
		go func() {
			for i := 0; i < segments; i++ {
				seg := testServerDataSegment(uint32(i), payload)
				seg.transport = common.StreamTransport
				if err := sender.writeOneSegment(seg); err != nil {
					sendErr <- err
					return
				}
			}
			sendErr <- nil
		}()

		current, previous := streamReplayCache.Sizes()
		for i := 0; i < segments; i++ {
			if _, err := client.readOneSegment(); err != nil {
				t.Fatalf("readOneSegment() failed: %v", err)
			}
		}
		if err := <-sendErr; err != nil {
			t.Fatalf("writeOneSegment() failed: %v", err)
		}
		if c, p := streamReplayCache.Sizes(); c+p > current+previous {
			t.Errorf("client added %d entries to the replay cache, want 0", c+p-current-previous)
		}
	})

	t.Run("packet", func(t *testing.T) {
		block := newBlock(t, true)
		clientConn, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.ListenPacket() client failed: %v", err)
		}
		defer clientConn.Close()
		serverConn, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.ListenPacket() server failed: %v", err)
		}
		defer serverConn.Close()
		client := &PacketUnderlay{baseUnderlay: *newBaseUnderlay(true, 1400, nil), conn: clientConn, serverAddr: serverConn.LocalAddr(), block: block.Clone()}
		sender := &PacketUnderlay{baseUnderlay: *newBaseUnderlay(true, 1400, nil), conn: serverConn, serverAddr: clientConn.LocalAddr(), block: block.Clone()}

		current, previous := packetReplayCache.Sizes()
		for i := 0; i < segments; i++ {
			if err := sender.writeOneSegment(testServerDataSegment(uint32(i), payload), clientConn.LocalAddr()); err != nil {
				t.Fatalf("writeOneSegment() failed: %v", err)
			}
			if _, _, err := client.readOneSegment(); err != nil {
				t.Fatalf("readOneSegment() failed: %v", err)
			}
		}
		if c, p := packetReplayCache.Sizes(); c+p > current+previous {
			t.Errorf("client added %d entries to the replay cache, want 0", c+p-current-previous)
		}
	})
}

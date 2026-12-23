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
	"io"
	"net"
	"testing"
	"time"

	"github.com/enfein/mieru/v3/pkg/cipher"
	"github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/protocol/serveruser"
)

// Feed the real receive path datagrams from one endpoint without a socket.
type dispatchWire struct {
	net.PacketConn
	remote    net.Addr
	packets   [][]byte
	deadline  time.Time
	lastWrite []byte
}

func (c *dispatchWire) LocalAddr() net.Addr { return common.NetAddr{Net: "udp", Str: "127.0.0.1:9000"} }
func (c *dispatchWire) SetReadDeadline(t time.Time) error {
	c.deadline = t
	return nil
}
func (c *dispatchWire) ReadFrom(dst []byte) (int, net.Addr, error) {
	if !c.deadline.IsZero() && time.Now().After(c.deadline) {
		return 0, nil, io.ErrClosedPipe
	}
	if len(c.packets) == 0 {
		return 0, nil, io.EOF
	}
	packet := c.packets[0]
	c.packets = c.packets[1:]
	return copy(dst, packet), c.remote, nil
}
func (c *dispatchWire) WriteTo(p []byte, _ net.Addr) (int, error) {
	c.lastWrite = append(c.lastWrite[:0], p...)
	return len(p), nil
}

func TestUDPDispatchEndpointLifecycle(t *testing.T) {
	addr := &net.UDPAddr{IP: net.ParseIP("fe80::1"), Port: 8000, Zone: "eth0"}
	wire := &dispatchWire{remote: addr}
	credential := cipher.HashPassword([]byte(t.Name()), []byte("alice"))
	users := userMap(makeTestUser("alice", credential))
	u := &PacketUnderlay{baseUnderlay: *newBaseUnderlay(false, 1400, nil), conn: wire, serverUsers: testServerUserRegistry(users)}
	add := func(id uint32, password []byte) *Session {
		t.Helper()
		s := NewSession(id, false, u.MTU(), nil, nil)
		if err := u.AddSession(s, addr); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := u.RemoveSession(s); err != nil {
				t.Error(err)
			}
		})
		block, err := cipher.BlockCipherFromPassword(password, true)
		if err != nil {
			t.Fatal(err)
		}
		s.block.Store(&block) // Installed after admission, as in Session.input.
		return s
	}
	add(1, []byte("another credential"))
	second := add(2, credential)
	policy := serveruser.BuildPolicies(users)["alice"]
	second.userPolicy.Store(&policy)
	packet := func(id uint32, text string) []byte {
		return buildServerUserPacketWire(t, credential, "alice", testSessionSegment(openSessionRequest, id, common.PacketTransport), []byte(text), nil)
	}
	wire.packets = [][]byte{packet(3, "first payload"), packet(4, "other payload")}
	meta := wire.packets[0][:packetNonHeaderPosition]
	for _, other := range []net.UDPAddr{
		{IP: addr.IP, Port: addr.Port + 1, Zone: addr.Zone},
		{IP: addr.IP, Port: addr.Port, Zone: "eth1"},
	} {
		if _, _, _, ok := u.tryDecryptExistingSession(meta, other.String()); ok {
			t.Fatalf("matched wrong endpoint %s", &other)
		}
	}
	first, _, err := u.readOneSegment()
	if err != nil {
		t.Fatal(err)
	}
	if first.serverUserAuthentication.Valid() || first.serverUserPolicy.Name() != "alice" || first.block != *second.block.Load() {
		t.Fatal("did not use the matching established session and its policy")
	}
	if err := u.RemoveSession(second); err != nil {
		t.Fatal(err)
	}
	closeMeta := decodePacketMetadataForTest(t, *second.block.Load(), wire.lastWrite).(*sessionStruct)
	if closeMeta.Protocol() != closeSessionRequest || closeMeta.sessionID != second.id {
		t.Fatalf("removing session sent %v, want close for session %d", closeMeta, second.id)
	}
	next, _, err := u.readOneSegment()
	if err != nil {
		t.Fatal(err)
	}
	if !next.serverUserAuthentication.Valid() || next.serverUserPolicy.Name() != "alice" {
		t.Fatal("removed candidate bypassed fresh user discovery")
	}
	if string(first.payload) != "first payload" || string(next.payload) != "other payload" {
		t.Fatal("reusing wire storage corrupted previously delivered payload")
	}
	replacement := add(second.id, credential)
	if err := u.RemoveSession(second); err != nil {
		t.Fatal(err)
	}
	if current, ok := u.sessionMap.Load(second.id); !ok || current != replacement {
		t.Fatal("stale cleanup detached a replacement session")
	}
	if _, block, _, ok := u.tryDecryptExistingSession(meta, addr.String()); !ok || block != *replacement.block.Load() {
		t.Fatal("stale cleanup lost the replacement endpoint candidate")
	}
}

func TestUDPDispatchSlowReceiver(t *testing.T) {
	u := &PacketUnderlay{baseUnderlay: *newBaseUnderlay(false, 1400, nil)}
	slow := NewSession(1, false, 1400, nil, nil)
	fast := NewSession(2, false, 1400, nil, nil)
	u.sessionMap.Store(slow.id, slow)
	defer close(u.done)
	data := testDataSegment(slow.id, 1, []byte("pending"), common.PacketTransport)
	ack := testDataSegment(slow.id, 2, nil, common.PacketTransport)
	ack.metadata.(*dataAckStruct).protocol = uint8(ackClientToServer)
	request := testSessionSegment(closeSessionRequest, slow.id, common.PacketTransport)
	response := testSessionSegment(closeSessionResponse, slow.id, common.PacketTransport)
	other := testDataSegment(fast.id, 1, []byte("unrelated"), common.PacketTransport)
	done := make(chan error, 1)
	go func() {
		for i := 0; i < cap(slow.recvChan); i++ {
			u.dispatchPacketData(slow, data)
		}
		for i := 0; i < cap(slow.recvChan); i++ {
			u.dispatchPacketData(slow, ack)
		}
		for i := 0; i < closeRequestTxLimit+1; i++ {
			for _, control := range []*segment{request, response} {
				if err := u.onCloseSession(control); err != nil {
					done <- err
					return
				}
			}
		}
		u.dispatchPacketData(fast, other)
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("saturated session blocked the receiver")
	}
	if len(fast.recvChan) == 0 || <-fast.recvChan != other {
		t.Fatal("other session lost its data")
	}
	for len(slow.recvChan) > 1+2*closeRequestTxLimit {
		if <-slow.recvChan != data {
			t.Fatal("overload displaced earlier data")
		}
	}
	if len(slow.recvChan) == 0 || <-slow.recvChan != ack {
		t.Fatal("data saturation starved the cumulative ACK")
	}
	for i := 0; i < closeRequestTxLimit; i++ {
		if len(slow.recvChan) < 2 || <-slow.recvChan != request || <-slow.recvChan != response {
			t.Fatal("data/ACK saturation lost or reordered close controls")
		}
	}
}

func TestUDPDispatchConcurrentWrites(t *testing.T) {
	block, err := cipher.BlockCipherFromPassword([]byte(t.Name()), true)
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan []byte, 2)
	release := make(chan struct{})
	defer close(release)
	conn := &filterPacketConn{shouldDropWrite: func(p []byte) bool {
		entered <- p
		<-release
		return true
	}}
	u := &PacketUnderlay{baseUnderlay: *newBaseUnderlay(false, 1400, nil), conn: conn}
	addr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 9000}
	results := make(chan error, 2)
	for id := uint32(1); id <= 2; id++ {
		seg := testSessionSegment(closeSessionResponse, id, common.PacketTransport)
		seg.block = block
		go func() { results <- u.writeOneSegment(seg, addr) }()
	}
	var packets [2][]byte
	for i := range packets {
		select {
		case packets[i] = <-entered:
		case err := <-results:
			t.Fatalf("write exited before release: %v", err)
		case <-time.After(time.Second):
			t.Fatal("one blocked UDP write serialized an independent session")
		}
	}
	first := decodePacketMetadataForTest(t, block, packets[0]).(*sessionStruct)
	second := decodePacketMetadataForTest(t, block, packets[1]).(*sessionStruct)
	if first.sessionID == second.sessionID || first.sessionID+second.sessionID != 3 {
		t.Fatal("overlapping writes reused the same packet storage")
	}
	release <- struct{}{}
	release <- struct{}{}
	for range packets {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}

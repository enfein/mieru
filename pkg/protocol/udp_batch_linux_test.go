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

//go:build linux && !android

package protocol

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/enfein/mieru/v3/pkg/common"
)

// Capture actual kernel buffer sizes before Mux configures each listener.
type bufferProbe struct {
	conn *net.UDPConn
	size int
}

type probeListeners chan bufferProbe

func (p probeListeners) ListenPacket(ctx context.Context, network, address string) (net.PacketConn, error) {
	var lc net.ListenConfig
	conn, err := lc.ListenPacket(ctx, network, address)
	if err != nil {
		return nil, err
	}
	udp := conn.(*net.UDPConn)
	if err := udp.SetReadBuffer(32 << 10); err != nil {
		conn.Close()
		return nil, err
	}
	size, err := receiveBufferSize(udp)
	if err != nil {
		conn.Close()
		return nil, err
	}
	p <- bufferProbe{udp, size}
	return conn, nil
}

func TestUDPBufferNotMultipliedAcrossListeners(t *testing.T) {
	endpoint := func(ip string) UnderlayProperties {
		return NewUnderlayProperties(1400, common.PacketTransport, &net.UDPAddr{IP: net.ParseIP(ip)}, nil)
	}
	listeners := make(probeListeners, 3)
	mux := NewMux(false).SetServerUsers(users).SetPacketListenerFactory(listeners).
		SetEndpoints([]UnderlayProperties{endpoint("127.0.0.1"), endpoint("127.0.0.1")})
	defer mux.Close()
	if err := mux.Start(); err != nil {
		t.Fatal(err)
	}
	if err := mux.UpdateEndpoints([]UnderlayProperties{endpoint("0.0.0.0")}); err != nil {
		t.Fatal(err)
	}
	if len(listeners) != 3 {
		t.Fatalf("opened %d listeners, want 3", len(listeners))
	}
	for len(listeners) != 0 {
		p := <-listeners
		if size, err := receiveBufferSize(p.conn); err != nil || size != p.size {
			t.Fatalf("receive buffer changed from %d to %d: %v", p.size, size, err)
		}
	}
}

func batchTestSocket(t *testing.T, network string, ip net.IP) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP(network, &net.UDPAddr{IP: ip})
	if errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EADDRNOTAVAIL) {
		t.Skipf("%s loopback unavailable: %v", network, err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestUDPBatchReadAndReply(t *testing.T) {
	v4 := net.IPv4(127, 0, 0, 1)
	for _, tc := range []struct {
		network, family string
		bind, ip        net.IP
	}{
		{"udp4", "udp4", v4, v4},
		{"udp", "udp4", net.IPv6unspecified, v4},
		{"udp", "udp6", net.IPv6unspecified, net.IPv6loopback},
	} {
		t.Run(tc.network+"/"+tc.family, func(t *testing.T) {
			server := serverPacketConn(batchTestSocket(t, tc.network, tc.bind))
			local := server.LocalAddr().(*net.UDPAddr)
			if tc.network == "udp" && local.IP.To4() != nil {
				t.Skip("dual-stack UDP unavailable")
			}
			peer := batchTestSocket(t, tc.family, tc.ip)
			dst := &net.UDPAddr{IP: tc.ip, Port: local.Port}
			// A short first destination must not truncate a prefetched packet.
			// Keep the previous reads alive across the next batch refill.
			var saved [][]byte
			for round := 0; round < 2; round++ {
				for _, p := range [][]byte{{1, 2}, bytes.Repeat([]byte{byte(round + 3)}, 1500)} {
					if _, err := peer.WriteTo(p, dst); err != nil {
						t.Fatal(err)
					}
				}
				for _, size := range []int{1, 1500} {
					p := make([]byte, size)
					if size == 1500 {
						if err := server.SetReadDeadline(time.Unix(1, 0)); err != nil {
							t.Fatal(err)
						}
						if _, _, err := server.ReadFrom(p); !errors.Is(err, os.ErrDeadlineExceeded) {
							t.Fatalf("prefetched read after deadline = %v", err)
						}
						if err := server.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
							t.Fatal(err)
						}
					}
					n, addr, err := server.ReadFrom(p)
					if err != nil || n != size || addr.String() != peer.LocalAddr().String() {
						t.Fatalf("read = %d, %v, %v; want %d from %v", n, addr, err, size, peer.LocalAddr())
					}
					saved = append(saved, p)
					if _, err := server.WriteTo(p, addr); err != nil {
						t.Fatal(err)
					}
					var reply [1500]byte
					n, _, err = peer.ReadFrom(reply[:])
					if err != nil || !bytes.Equal(reply[:n], p) {
						t.Fatalf("incorrect reply (%d bytes): %v", n, err)
					}
				}
			}
			for i, want := range []byte{1, 3, 1, 4} {
				if !bytes.Equal(saved[i], bytes.Repeat([]byte{want}, len(saved[i]))) {
					t.Fatalf("datagram %d was corrupted", i)
				}
			}
		})
	}
}

func TestUDPBatchDeadlineAndClose(t *testing.T) {
	conn := serverPacketConn(batchTestSocket(t, "udp4", net.IPv4(127, 0, 0, 1)))
	if err := conn.SetDeadline(time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	buf := []byte{1}
	if _, _, err := conn.ReadFrom(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expired read = %v, want timeout", err)
	}
	if _, err := conn.WriteTo(buf, conn.LocalAddr()); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expired write = %v, want timeout", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.WriteTo(buf, conn.LocalAddr()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write after close = %v, want net.ErrClosed", err)
	}
}

func TestUDPBatchPartialWrite(t *testing.T) {
	ip := net.IPv4(127, 0, 0, 1)
	server := serverPacketConn(batchTestSocket(t, "udp4", ip)).(*udpBatchConn)
	peer := batchTestSocket(t, "udp4", ip)
	// Linux sendmmsg returns the successful prefix, then EMSGSIZE when
	// called on the remainder. Only that datagram should fail.
	packets := [][]byte{{1}, make([]byte, 65536), {3}, {4}}
	type result struct {
		n   int
		err error
	}
	results := make([]chan result, len(packets))
	// Hold the writer just long enough to line up a known batch in order,
	// independent of goroutine scheduling. Don't wait on wall-clock sleeps.
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	server.writeMu.Lock()
	var batch []*udpBatchWrite
	for i, payload := range packets {
		results[i] = make(chan result, 1)
		go func(p []byte, done chan<- result) {
			n, err := server.WriteTo(p, peer.LocalAddr())
			done <- result{n, err}
		}(payload, results[i])
		select {
		case w := <-server.pending:
			batch = append(batch, w)
		case <-timeout.C:
			for _, w := range batch {
				server.pending <- w
			}
			server.writeMu.Unlock()
			t.Fatal("timed out waiting for concurrent writes")
		}
	}
	for _, w := range batch {
		server.pending <- w
	}
	server.writeMu.Unlock()
	for i, done := range results {
		r := <-done
		if i == 1 {
			if r.n != 0 || !errors.Is(r.err, syscall.EMSGSIZE) {
				t.Fatalf("oversize write = %d, %v; want EMSGSIZE", r.n, r.err)
			}
			continue
		}
		if r.err != nil || r.n != len(packets[i]) {
			t.Fatalf("write %d = %d, %v", i, r.n, r.err)
		}
		var buf [8]byte
		n, _, err := peer.ReadFrom(buf[:])
		if err != nil || !bytes.Equal(buf[:n], packets[i]) {
			t.Fatalf("got %v, %v; want %v", buf[:n], err, packets[i])
		}
	}
}

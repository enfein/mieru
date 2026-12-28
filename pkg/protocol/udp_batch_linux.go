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
	"errors"
	"io"
	"net"
	"sync"
	"syscall"

	"github.com/enfein/mieru/v3/pkg/metrics"
	"golang.org/x/net/ipv6"
)

const udpBatchSize = 16

var (
	udpBatchReads        = metrics.RegisterMetric("udp recovery", "BatchReads", metrics.COUNTER)
	udpBatchReadPackets  = metrics.RegisterMetric("udp recovery", "BatchReadPackets", metrics.COUNTER)
	udpBatchWrites       = metrics.RegisterMetric("udp recovery", "BatchWrites", metrics.COUNTER)
	udpBatchWritePackets = metrics.RegisterMetric("udp recovery", "BatchWritePackets", metrics.COUNTER)
	udpBatchFallbacks    = metrics.RegisterMetric("udp recovery", "BatchFallbacks", metrics.COUNTER)
)

type udpBatchConn struct {
	net.PacketConn
	socket *ipv6.PacketConn
	raw    syscall.RawConn

	readMu     sync.Mutex
	readSingle bool
	reads      [udpBatchSize]ipv6.Message
	buffered   []ipv6.Message

	writeMu       sync.Mutex
	writeSingle   bool
	writes        [udpBatchSize]ipv6.Message
	free, pending chan *udpBatchWrite
}

type udpBatchWrite struct {
	buf  [1][]byte
	addr net.Addr
	n    int
	err  error
}

func serverPacketConn(c net.PacketConn) net.PacketConn {
	udp, ok := c.(*net.UDPConn)
	if !ok || udp.RemoteAddr() != nil {
		return c
	}
	raw, err := udp.SyscallConn()
	if err != nil {
		return c
	}
	// On Linux the x/net batch methods use the socket's actual family:
	// they parse both sockaddr types and send IPv4 (including mapped
	// addresses) as AF_INET on either an IPv4 or a dual-stack socket.
	b := &udpBatchConn{
		PacketConn: c,
		socket:     ipv6.NewPacketConn(udp),
		raw:        raw,
		free:       make(chan *udpBatchWrite, udpBatchSize),
		pending:    make(chan *udpBatchWrite, udpBatchSize),
	}
	var requests [udpBatchSize]udpBatchWrite
	var buffers [udpBatchSize][]byte
	// PacketUnderlay reads at most 1500 bytes per datagram. Read the first
	// directly into its destination and retain only the prefetched packets.
	var storage [udpBatchSize - 1][1500]byte
	for i := range b.reads {
		b.free <- &requests[i]
		if i > 0 {
			buffers[i] = storage[i-1][:]
		}
		b.reads[i].Buffers = buffers[i : i+1]
	}
	return b
}

func udpBatchUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EAFNOSUPPORT)
}

func (c *udpBatchConn) ReadFrom(p []byte) (int, net.Addr, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if len(c.buffered) > 0 {
		// Check Close and the current deadline through Go's poller without
		// touching the socket or consuming the buffered packet on timeout.
		if err := c.raw.Read(func(uintptr) bool { return true }); err != nil {
			return 0, nil, err
		}
		m := &c.buffered[0]
		c.buffered = c.buffered[1:]
		return copy(p, m.Buffers[0][:m.N]), m.Addr, nil
	}
	if c.readSingle || len(p) == 0 {
		return c.PacketConn.ReadFrom(p)
	}
	first := &c.reads[0]
	first.Buffers[0] = p
	defer func() { first.Buffers[0] = nil }()
	for {
		n, err := c.socket.ReadBatch(c.reads[:], 0)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if udpBatchUnsupported(err) {
				c.readSingle = true
				udpBatchFallbacks.Add(1)
				return c.PacketConn.ReadFrom(p)
			}
			return 0, nil, err
		}
		if n == 0 {
			return 0, nil, io.ErrNoProgress
		}
		udpBatchReads.Add(1)
		udpBatchReadPackets.Add(int64(n))
		c.buffered = c.reads[1:n]
		return first.N, first.Addr, nil
	}
}

func (c *udpBatchConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	// Delegate empty messages and address validation to net.UDPConn. x/net
	// would silently truncate a port outside the uint16 range.
	a, ok := addr.(*net.UDPAddr)
	if len(p) == 0 || !ok || a == nil || a.IP.To16() == nil || a.Port < 0 || a.Port > 65535 {
		return c.PacketConn.WriteTo(p, addr)
	}
	w := <-c.free
	w.buf[0], w.addr = p, addr
	c.pending <- w
	// The next locker sends everything already queued, including its own
	// request. Every caller crosses this lock before releasing its payload;
	// a nil buffer means another caller already sent it on our behalf.
	c.writeMu.Lock()
	if w.buf[0] != nil {
		c.flushWrites(len(c.pending))
	}
	c.writeMu.Unlock()
	n, err := w.n, w.err
	*w = udpBatchWrite{}
	c.free <- w
	return n, err
}

// flushWrites runs with writeMu held. sendmmsg may succeed for only a
// prefix; never resend it or charge a bad destination to the next caller.
func (c *udpBatchConn) flushWrites(count int) {
	var requests [udpBatchSize]*udpBatchWrite
	for i := range requests[:count] {
		w := <-c.pending
		requests[i] = w
		c.writes[i] = ipv6.Message{Buffers: w.buf[:], Addr: w.addr}
	}
	for i := 0; i < count; {
		if c.writeSingle {
			w := requests[i]
			w.n, w.err = c.PacketConn.WriteTo(w.buf[0], w.addr)
			i++
			continue
		}
		n, err := c.socket.WriteBatch(c.writes[i:count], 0)
		// x/net can return -1 on syscall errors.
		if n > 0 {
			udpBatchWrites.Add(1)
			udpBatchWritePackets.Add(int64(n))
			for end := i + n; i < end; i++ {
				requests[i].n = c.writes[i].N
			}
			// Linux reports only a count on success, even if partial.
			continue
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if udpBatchUnsupported(err) {
			c.writeSingle = true
			udpBatchFallbacks.Add(1)
			continue
		}
		if err == nil {
			err = io.ErrNoProgress
		}
		requests[i].err = err
		i++
	}
	for i, w := range requests[:count] {
		w.buf[0] = nil
		c.writes[i] = ipv6.Message{}
	}
}

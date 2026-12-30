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

//go:build windows

package common

import (
	"net"
	"syscall"
	"unsafe"
)

// fionread is Winsock2's FIONREAD ioctl code: _IOR('f', 127, u_long).
const fionread uint32 = 0x4004667f

// DrainConnNonBlocking drains buffered unread bytes from conn's underlying OS
// receive buffer without blocking, bypassing any net.Conn read deadline.
//
// Callers must ensure no other goroutine is concurrently reading from conn,
// as FIONREAD followed by synchronous WSARecv can block if a concurrent reader
// consumes the queued bytes in between.
//
// It returns the number of bytes drained.
func DrainConnNonBlocking(conn net.Conn, scratch []byte) int64 {
	rawConn, err := syscallConnFrom(conn)
	if err != nil || rawConn == nil {
		return 0
	}
	if len(scratch) == 0 {
		var fallback [4096]byte
		scratch = fallback[:]
	}

	var drained int64
	_ = rawConn.Control(func(fd uintptr) {
		h := syscall.Handle(fd)
		for drained < maxNonBlockingDrainBytes {
			var pending uint32
			var cbbr uint32
			ioctlErr := syscall.WSAIoctl(
				h,
				fionread,
				nil,
				0,
				(*byte)(unsafe.Pointer(&pending)),
				uint32(unsafe.Sizeof(pending)),
				&cbbr,
				nil,
				0,
			)
			if ioctlErr != nil || pending == 0 {
				return
			}

			toRead := uint32(len(scratch))
			if pending < toRead {
				toRead = pending
			}
			if remaining := maxNonBlockingDrainBytes - drained; int64(toRead) > remaining {
				toRead = uint32(remaining)
			}

			wsaBuf := syscall.WSABuf{
				Len: toRead,
				Buf: &scratch[0],
			}
			var recvd uint32
			var flags uint32
			recvErr := syscall.WSARecv(h, &wsaBuf, 1, &recvd, &flags, nil, nil)
			if recvd > 0 {
				drained += int64(recvd)
			}
			if recvErr != nil || recvd == 0 {
				return
			}
		}
	})
	return drained
}

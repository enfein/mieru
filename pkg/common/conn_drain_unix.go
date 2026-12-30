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

//go:build unix

package common

import (
	"net"
	"syscall"
)

// DrainConnNonBlocking drains buffered unread bytes from conn's underlying OS
// receive buffer without blocking, bypassing any net.Conn read deadline.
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
		for drained < maxNonBlockingDrainBytes {
			buf := scratch
			if remaining := maxNonBlockingDrainBytes - drained; int64(len(buf)) > remaining {
				buf = buf[:int(remaining)]
			}
			n, readErr := syscall.Read(int(fd), buf)
			if n > 0 {
				drained += int64(n)
			}
			if readErr == syscall.EINTR {
				continue
			}
			if readErr == syscall.EAGAIN || readErr == syscall.EWOULDBLOCK {
				return
			}
			if readErr != nil || n == 0 {
				return
			}
		}
	})
	return drained
}

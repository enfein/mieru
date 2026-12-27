// Copyright (C) 2025  mieru authors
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

package internal

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/enfein/mieru/v3/apis/constant"
	"github.com/enfein/mieru/v3/apis/model"
	"github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/stderror"
)

const defaultPostDialHandshakeTimeout = 10 * time.Second

// PostDialHandshake completes the handshake after API client is connected to a server.
func PostDialHandshake(ctx context.Context, conn net.Conn, destination model.NetAddrSpec) (*model.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	req := &model.Request{
		DstAddr: destination.AddrSpec,
	}
	isTCP := strings.HasPrefix(destination.Network(), "tcp")
	isUDP := strings.HasPrefix(destination.Network(), "udp")
	if isTCP {
		req.Command = constant.Socks5ConnectCmd
	} else if isUDP {
		req.Command = constant.Socks5UDPAssociateCmd
	} else {
		return nil, fmt.Errorf("unsupported network type %s", destination.Network())
	}

	handshakeCtx, cancel := context.WithTimeout(ctx, defaultPostDialHandshakeTimeout)
	defer cancel()

	deadline, hasDeadline := handshakeCtx.Deadline()
	// Reset deadlines after the cancellation watcher exits so a late ctx
	// cancellation cannot leave a stale deadline on a live connection.
	defer conn.SetDeadline(time.Time{})
	if hasDeadline {
		conn.SetDeadline(deadline)
	}
	stopCancelWatcher := setConnDeadlineOnContextDone(handshakeCtx, conn)
	defer stopCancelWatcher()

	if err := req.WriteToSocks5(conn); err != nil {
		err = wrapHandshakeIOError(ctx, deadline, hasDeadline, err)
		common.NotifyHandshakeTimeout(conn, err)
		return nil, fmt.Errorf("failed to write socks5 connection request to the server: %w", err)
	}

	resp := &model.Response{}
	if err := resp.ReadFromSocks5(conn); err != nil {
		err = wrapHandshakeIOError(ctx, deadline, hasDeadline, err)
		common.NotifyHandshakeTimeout(conn, err)
		return nil, fmt.Errorf("failed to read socks5 connection response from the server: %w", err)
	}
	if resp.Reply != 0 {
		return nil, fmt.Errorf("server returned socks5 error code %d", resp.Reply)
	}
	return resp, nil
}

func setConnDeadlineOnContextDone(ctx context.Context, conn net.Conn) func() {
	done := ctx.Done()
	if done == nil {
		return func() {}
	}

	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-done:
			conn.SetDeadline(time.Now())
		case <-stop:
		}
	}()
	return func() {
		close(stop)
		<-stopped
	}
}

func wrapHandshakeIOError(ctx context.Context, deadline time.Time, hasDeadline bool, err error) error {
	if !stderror.IsTimeout(err) {
		return err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if hasDeadline {
		if ctxDeadline, ok := ctx.Deadline(); ok && !ctxDeadline.After(deadline) {
			return context.DeadlineExceeded
		}
	}
	return err
}

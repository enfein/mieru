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

package stderror

import (
	"context"
	"fmt"
	"io"
	"testing"
)

type testNetError struct {
	timeout bool
}

func (e testNetError) Error() string   { return "test net error" }
func (e testNetError) Timeout() bool   { return e.timeout }
func (e testNetError) Temporary() bool { return false }

func TestIsTimeout(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "err_timeout", err: ErrTimeout, want: true},
		{name: "wrapped_err_timeout", err: fmt.Errorf("read failed: %w", ErrTimeout), want: true},
		{name: "deadline_exceeded", err: context.DeadlineExceeded, want: true},
		{name: "wrapped_deadline_exceeded", err: fmt.Errorf("handshake failed: %w", context.DeadlineExceeded), want: true},
		{name: "wrapped_net_timeout", err: fmt.Errorf("net read: %w", testNetError{timeout: true}), want: true},
		{name: "wrapped_net_non_timeout", err: fmt.Errorf("net read: %w", testNetError{timeout: false}), want: false},
		{name: "context_canceled", err: context.Canceled, want: false},
		{name: "wrapped_context_canceled", err: fmt.Errorf("handshake failed: %w", context.Canceled), want: false},
		{name: "eof", err: io.EOF, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTimeout(tc.err); got != tc.want {
				t.Fatalf("IsTimeout(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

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

package common

import (
	"sync"
	"testing"
	"time"
)

func TestClockRealTime(t *testing.T) {
	var clock Clock
	tests := []struct {
		name  string
		clock *Clock
	}{
		{"zero value", &clock},
		{"reset", &clock},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "reset" {
				clock.SetTime(time.Time{})
				clock.Reset()
			}
			before := time.Now()
			now := tt.clock.Now()
			after := time.Now()
			if now.Before(before) || now.After(after) {
				t.Errorf("Now() = %v, want time between %v and %v", now, before, after)
			}
		})
	}
}

func TestClockControlledTime(t *testing.T) {
	var clock, other Clock
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	other.SetTime(start)
	tests := []struct {
		name string
		set  time.Time
	}{
		{"zero time", time.Time{}},
		{"wall time", start},
		{"monotonic time", time.Now()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock.SetTime(tt.set)
			want := tt.set
			for _, d := range []time.Duration{0, time.Hour, -time.Minute, time.Nanosecond} {
				clock.Advance(d)
				want = want.Add(d)
				for i := 0; i < 2; i++ {
					if got := clock.Now(); got != want {
						t.Errorf("Now() = %v, want %v", got, want)
					}
				}
			}
			if got := other.Now(); got != start {
				t.Errorf("other.Now() = %v, want %v", got, start)
			}
		})
	}
}

func TestClockAdvanceRealTime(t *testing.T) {
	for _, reset := range []bool{false, true} {
		func() {
			var clock Clock
			if reset {
				clock.SetTime(time.Time{})
				clock.Reset()
			}
			defer func() {
				if recover() == nil {
					t.Error("Advance() with real time did not panic")
				}
			}()
			clock.Advance(time.Second)
		}()
	}
}

func TestClockMonoRealTime(t *testing.T) {
	var clock Clock
	before := time.Now().Unix()
	secPkg := MonoUnixSec()
	secClock := clock.MonoUnixSec()
	tickPkg := MonoTick5s()
	tickClock := clock.MonoTick5s()
	after := time.Now().Unix()

	if secPkg < before-1 || secPkg > after+1 {
		t.Errorf("MonoUnixSec() = %d, want within [%d, %d]", secPkg, before-1, after+1)
	}
	if secClock < secPkg {
		t.Errorf("clock.MonoUnixSec() = %d < previous MonoUnixSec() = %d", secClock, secPkg)
	}
	if tickPkg != uint64(secPkg/5) && tickPkg != uint64((secPkg+1)/5) {
		t.Errorf("MonoTick5s() = %d, incompatible with MonoUnixSec() = %d", tickPkg, secPkg)
	}
	if tickClock < tickPkg {
		t.Errorf("clock.MonoTick5s() = %d < previous MonoTick5s() = %d", tickClock, tickPkg)
	}
}

func TestClockMonoControlled(t *testing.T) {
	var clock Clock
	tests := []struct {
		name     string
		set      time.Time
		advance  time.Duration
		wantSec  int64
		wantTick uint64
	}{
		{
			name:     "epoch zero",
			set:      time.Unix(0, 0).UTC(),
			wantSec:  0,
			wantTick: 0,
		},
		{
			name:     "pre-epoch clamps tick to zero",
			set:      time.Time{},
			wantSec:  time.Time{}.Unix(),
			wantTick: 0,
		},
		{
			name:     "tick boundary 4s",
			set:      time.Unix(4, 999_000_000).UTC(),
			wantSec:  4,
			wantTick: 0,
		},
		{
			name:     "tick boundary 5s after sub-second advance",
			set:      time.Unix(4, 999_000_000).UTC(),
			advance:  time.Millisecond,
			wantSec:  5,
			wantTick: 1,
		},
		{
			name:     "tick boundary 9s",
			set:      time.Unix(9, 0).UTC(),
			wantSec:  9,
			wantTick: 1,
		},
		{
			name:     "tick boundary 10s",
			set:      time.Unix(9, 0).UTC(),
			advance:  time.Second,
			wantSec:  10,
			wantTick: 2,
		},
		{
			name:     "modern unix timestamp",
			set:      time.Unix(1_700_000_004, 0).UTC(),
			advance:  1 * time.Second,
			wantSec:  1_700_000_005,
			wantTick: 340_000_001,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clock.SetTime(tc.set)
			if tc.advance != 0 {
				clock.Advance(tc.advance)
			}
			if got := clock.MonoUnixSec(); got != tc.wantSec {
				t.Errorf("MonoUnixSec() = %d, want %d", got, tc.wantSec)
			}
			if got := clock.MonoTick5s(); got != tc.wantTick {
				t.Errorf("MonoTick5s() = %d, want %d", got, tc.wantTick)
			}
		})
	}

	clock.Reset()
	if got := clock.MonoUnixSec(); got < MonoUnixSec()-1 {
		t.Errorf("after Reset(), MonoUnixSec() = %d, want real time near %d", got, MonoUnixSec())
	}
}

func TestMonoUnixSecAtNoBackwardJump(t *testing.T) {
	anchor := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	anchorSec := anchor.Unix()

	// Simulated backward clock step must clamp elapsed to 0.
	if got := monoUnixSecAt(anchor, anchorSec, anchor.Add(-30*time.Second)); got != anchorSec {
		t.Errorf("monoUnixSecAt(backward) = %d, want %d", got, anchorSec)
	}
	// Forward step advances strictly by elapsed whole seconds.
	if got := monoUnixSecAt(anchor, anchorSec, anchor.Add(12*time.Second+900*time.Millisecond)); got != anchorSec+12 {
		t.Errorf("monoUnixSecAt(forward) = %d, want %d", got, anchorSec+12)
	}
}

func TestClockMonoConcurrent(t *testing.T) {
	var clock Clock
	clock.SetTime(time.Unix(1_700_000_000, 0).UTC())

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = clock.MonoUnixSec()
				_ = clock.MonoTick5s()
				clock.Advance(time.Second)
			}
		}()
	}
	wg.Wait()
	if got, want := clock.MonoUnixSec(), int64(1_700_000_000+8*200); got != want {
		t.Errorf("after concurrent Advance, MonoUnixSec() = %d, want %d", got, want)
	}
}

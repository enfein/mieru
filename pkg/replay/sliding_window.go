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

package replay

import "sync"

const (
	// SlidingWindowSize is the number of UDP packet numbers tracked by SlidingWindow.
	SlidingWindowSize = 256
)

// SlidingWindow implements a 256-packet sliding anti-replay window for
// established protocol v4 UDP associations.
//
// Callers invoke PreCheck before Header/Payload AEAD verification and Commit
// only after AEAD and zero-padding verification succeed.
//
// Its zero value is ready to use. All methods are safe for concurrent use.
//
// A SlidingWindow must not be copied after first use.
type SlidingWindow struct {
	mu        sync.Mutex
	maxPktNum uint64
	bitmap    [4]uint64
}

// NewSlidingWindow returns a new initialized 256-packet SlidingWindow.
func NewSlidingWindow() *SlidingWindow {
	return &SlidingWindow{}
}

// PreCheck checks whether pktNum is acceptable before AEAD authentication
// without mutating the window.
//
// It returns false if pktNum == 0, if pktNum falls behind the 256-packet window,
// or if pktNum has already been committed.
func (w *SlidingWindow) PreCheck(pktNum uint64) bool {
	if pktNum == 0 {
		return false
	}
	w.mu.Lock()
	ok := w.checkLocked(pktNum)
	w.mu.Unlock()
	return ok
}

// Commit validates pktNum and records it in the sliding window after AEAD and
// zero-padding verification succeed.
//
// It returns true if pktNum was newly committed.
func (w *SlidingWindow) Commit(pktNum uint64) bool {
	if pktNum == 0 {
		return false
	}
	w.mu.Lock()
	if !w.checkLocked(pktNum) {
		w.mu.Unlock()
		return false
	}
	if pktNum > w.maxPktNum {
		if w.maxPktNum == 0 {
			w.bitmap = [4]uint64{1, 0, 0, 0}
		} else {
			shift := pktNum - w.maxPktNum
			if shift >= SlidingWindowSize {
				w.bitmap = [4]uint64{1, 0, 0, 0}
			} else {
				wordShift := int(shift >> 6)
				bitShift := shift & 63
				if bitShift == 0 {
					for i := 3; i >= wordShift; i-- {
						w.bitmap[i] = w.bitmap[i-wordShift]
					}
					for i := wordShift - 1; i >= 0; i-- {
						w.bitmap[i] = 0
					}
				} else {
					invShift := 64 - bitShift
					for i := 3; i > wordShift; i-- {
						w.bitmap[i] = (w.bitmap[i-wordShift] << bitShift) | (w.bitmap[i-wordShift-1] >> invShift)
					}
					w.bitmap[wordShift] = w.bitmap[0] << bitShift
					for i := wordShift - 1; i >= 0; i-- {
						w.bitmap[i] = 0
					}
				}
				w.bitmap[0] |= 1
			}
		}
		w.maxPktNum = pktNum
	} else {
		delta := w.maxPktNum - pktNum
		w.bitmap[delta>>6] |= uint64(1) << (delta & 63)
	}
	w.mu.Unlock()
	return true
}

func (w *SlidingWindow) checkLocked(pktNum uint64) bool {
	if pktNum > w.maxPktNum {
		return true
	}
	delta := w.maxPktNum - pktNum
	if delta >= SlidingWindowSize {
		return false
	}
	return (w.bitmap[delta>>6] & (uint64(1) << (delta & 63))) == 0
}

// MaxPktNum returns the highest packet number committed so far, or 0 if empty.
func (w *SlidingWindow) MaxPktNum() uint64 {
	w.mu.Lock()
	v := w.maxPktNum
	w.mu.Unlock()
	return v
}

// Reset clears all recorded packet numbers from the window.
func (w *SlidingWindow) Reset() {
	w.mu.Lock()
	w.maxPktNum = 0
	w.bitmap = [4]uint64{}
	w.mu.Unlock()
}

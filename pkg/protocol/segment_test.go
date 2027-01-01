// Copyright (C) 2023  mieru authors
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
	mrand "math/rand"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/common"
)

func TestMaxFragmentSize(t *testing.T) {
	tests := []struct {
		name      string
		mtu       int
		transport common.TransportProtocol
		mode      appctlpb.LowEntropyMode
		want      int
		wantErr   bool
	}{
		{"stream off", 1400, common.StreamTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_OFF, maxPDU, false},
		{"stream mode 32", 1400, common.StreamTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_32, 32764, false},
		{"stream mode 40", 1400, common.StreamTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_40, maxPDU, false},
		{"stream mode 48", 1400, common.StreamTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_48, maxPDU, false},
		{"stream mode 56", 1400, common.StreamTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_56, maxPDU, false},
		{"packet off", 1400, common.PacketTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_OFF, 1400 - packetOverhead, false},
		{"packet mode 32", 1400, common.PacketTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_32, 656, false},
		{"packet mode 40", 1400, common.PacketTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_40, 820, false},
		{"packet mode 48", 1400, common.PacketTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_48, 984, false},
		{"packet mode 56", 1400, common.PacketTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_56, 1148, false},
		{"packet awkward MTU", packetOverhead + 9, common.PacketTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_48, 6, false},
		{"packet exact minimum MTU", packetOverhead + lowEntropyChunkLen, common.PacketTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_56, 7, false},
		{"packet zero capacity", packetOverhead + lowEntropyChunkLen - 1, common.PacketTransport, appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_32, 0, true},
		{"invalid stream mode", 1400, common.StreamTransport, appctlpb.LowEntropyMode(5), 0, true},
		{"invalid packet mode", 1400, common.PacketTransport, appctlpb.LowEntropyMode(5), 0, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := maxFragmentSize(test.mtu, test.transport, test.mode)
			if (err != nil) != test.wantErr {
				t.Fatalf("maxFragmentSize() error = %v, wantErr %v", err, test.wantErr)
			}
			if got != test.want {
				t.Errorf("maxFragmentSize() = %d, want %d", got, test.want)
			}
		})
	}
}

func TestMaxFragmentSizeInternal(t *testing.T) {
	testcases := []struct {
		mtu       int
		transport common.TransportProtocol
		want      int
	}{
		{
			1400,
			common.StreamTransport,
			maxPDU,
		},
		{
			1400,
			common.PacketTransport,
			1400 - packetOverhead,
		},
		{
			1400,
			common.UnknownTransport,
			1400 - packetOverhead,
		},
	}
	for _, tc := range testcases {
		got := maxFragmentSizeInternal(tc.mtu, tc.transport)
		if got != tc.want {
			t.Errorf("maxFragmentSizeInternal() = %d, want %d", got, tc.want)
		}
	}
}

func TestSegmentLessFunc(t *testing.T) {
	seg1 := &segment{
		metadata: &dataAckStruct{
			seq: 1,
		},
	}
	seg2 := &segment{
		metadata: &dataAckStruct{
			seq: 2,
		},
	}
	if !segmentLessFunc(seg1, seg2) {
		t.Errorf("segmentLessFunc(1, 2) = %v, want %v", false, true)
	}
}

// TestSegmentTree verifies capacity tracking, sequence bounds, removal, and
// reset behavior.
func TestSegmentTree(t *testing.T) {
	seg := &segment{
		metadata: &dataAckStruct{
			baseStruct: baseStruct{
				protocol: uint8(dataClientToServer),
			},
			seq: 100,
		},
		payload: []byte{0},
	}
	st := newSegmentTree(1)

	if ok := st.Insert(seg); !ok {
		t.Fatalf("ReplaceOrInsert() failed")
	}
	if ok := st.Insert(seg); ok {
		t.Fatalf("ReplaceOrInsert() is not failing when tree is full")
	}
	if st.Len() == 0 {
		t.Fatalf("segment tree has 0 item")
	}
	minSeq, err := st.MinSeq()
	if err != nil {
		t.Fatalf("MinSeq() failed: %v", err)
	}
	if minSeq != 100 {
		t.Fatalf("MinSeq() = %d, want %d", minSeq, 100)
	}
	maxSeq, err := st.MaxSeq()
	if err != nil {
		t.Fatalf("MaxSeq() failed: %v", err)
	}
	if maxSeq != 100 {
		t.Fatalf("MaxSeq() = %d, want %d", maxSeq, 100)
	}
	if st.Len() != 1 {
		t.Fatalf("Len() = %d, want %d", st.Len(), 1)
	}
	if st.Remaining() != 0 {
		t.Fatalf("Remaining() = %d, want %d", st.Remaining(), 0)
	}

	seg2, ok := st.DeleteMin()
	if !ok {
		t.Fatalf("Remove() failed")
	}
	if !reflect.DeepEqual(seg, seg2) {
		t.Fatalf("Segment not equal:\n%v\n%v", seg, seg2)
	}
	if _, err := st.MinSeq(); err == nil {
		t.Fatalf("MinSeq() is not failing when tree is empty")
	}
	if _, err := st.MaxSeq(); err == nil {
		t.Fatalf("MaxSeq() is not failing when tree is empty")
	}
	if st.Len() != 0 {
		t.Fatalf("Len() = %d, want %d", st.Len(), 0)
	}
	if st.Remaining() != 1 {
		t.Fatalf("Remaining() = %d, want %d", st.Remaining(), 1)
	}

	if ok := st.Insert(seg); !ok {
		t.Fatalf("ReplaceOrInsert() failed")
	}
	st.DeleteAll()
	if st.Len() != 0 {
		t.Fatalf("Len() = %d, want %d", st.Len(), 0)
	}
	if st.Remaining() != 1 {
		t.Fatalf("Remaining() = %d, want %d", st.Remaining(), 1)
	}
}

func TestSegmentTreeConcurrent(t *testing.T) {
	sessionID := uint32(mrand.Int31())
	st := newSegmentTree(1)
	var wg sync.WaitGroup
	wg.Add(2)

	// Producer.
	go func() {
		var i uint32 = 0
		for ; i < 100; i++ {
			seg := &segment{
				metadata: &dataAckStruct{
					baseStruct: baseStruct{
						protocol: uint8(dataClientToServer),
					},
					sessionID: sessionID,
					seq:       i,
				},
				payload: []byte{0},
			}
			for {
				ok := st.Insert(seg)
				if ok {
					break
				}
				time.Sleep(time.Duration(mrand.Intn(10)) * time.Millisecond)
			}

		}
		wg.Done()
	}()

	// Consumer.
	go func() {
		var i uint32 = 0
		var seg *segment
		var ok bool
		for ; i < 100; i++ {
			for {
				seg, ok = st.DeleteMin()
				if ok {
					break
				}
				time.Sleep(time.Duration(mrand.Intn(10)) * time.Millisecond)
			}
			id, err := seg.SessionID()
			if err != nil {
				t.Errorf("SessionID() failed: %v", err)
				wg.Done()
				return
			}
			if id != sessionID {
				t.Errorf("session ID = %d, want %d", id, sessionID)
			}
			seq, err := seg.Seq()
			if err != nil {
				t.Errorf("Seq() failed: %v", err)
				wg.Done()
				return
			}
			if seq != i {
				t.Errorf("sequence number = %d, want %d", seq, i)
				wg.Done()
				return
			}
		}
		wg.Done()
	}()

	wg.Wait()
}

func TestSegmentTreeDeleteMinIf(t *testing.T) {
	st := newSegmentTree(3)
	seg1 := &segment{
		metadata: &dataAckStruct{
			baseStruct: baseStruct{
				protocol: uint8(dataClientToServer),
			},
			seq: 100,
		},
	}
	seg2 := &segment{
		metadata: &dataAckStruct{
			baseStruct: baseStruct{
				protocol: uint8(dataClientToServer),
			},
			seq: 200,
		},
	}
	seg3 := &segment{
		metadata: &dataAckStruct{
			baseStruct: baseStruct{
				protocol: uint8(dataClientToServer),
			},
			seq: 300,
		},
	}
	if !st.Insert(seg3) || !st.Insert(seg2) || !st.Insert(seg1) {
		t.Fatalf("Insert segments failed")
	}

	f := func(s *segment) bool {
		seq, err := s.Seq()
		if err != nil {
			t.Errorf("Seq() failed: %v", err)
			return false
		}
		if seq == 100 {
			return true
		}
		return false
	}
	_, deleted := st.DeleteMinIf(f)
	if deleted != true {
		t.Errorf("got deleted = %v, want %v", deleted, true)
	}
	_, deleted = st.DeleteMinIf(f)
	if deleted != false {
		t.Errorf("got deleted = %v, want %v", deleted, true)
	}
	if st.Len() != 2 {
		t.Errorf("got Len() = %v, want %v", st.Len(), 2)
	}
}

func TestSegmentTreeAscend(t *testing.T) {
	st := newSegmentTree(3)
	seg1 := &segment{
		metadata: &dataAckStruct{
			baseStruct: baseStruct{
				protocol: uint8(dataClientToServer),
			},
			seq: 100,
		},
	}
	seg2 := &segment{
		metadata: &dataAckStruct{
			baseStruct: baseStruct{
				protocol: uint8(dataClientToServer),
			},
			seq: 200,
		},
	}
	seg3 := &segment{
		metadata: &dataAckStruct{
			baseStruct: baseStruct{
				protocol: uint8(dataClientToServer),
			},
			seq: 300,
		},
	}
	if !st.Insert(seg3) || !st.Insert(seg2) || !st.Insert(seg1) {
		t.Fatalf("Insert segments failed")
	}

	got := make([]uint32, 0)
	st.Ascend(func(s *segment) bool {
		seq, err := s.Seq()
		if err != nil {
			return false
		}
		got = append(got, seq)
		return true
	})
	want := []uint32{100, 200, 300}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestSegmentTreeBytes(t *testing.T) {
	tests := []struct {
		name  string
		apply func(t *testing.T, st *segmentTree)
		want  int
	}{
		{
			name: "insert",
			apply: func(t *testing.T, st *segmentTree) {
				if !st.Insert(testDataSegment(1, 1, []byte("abcd"), common.StreamTransport)) {
					t.Fatal("insert 1 failed")
				}
				if !st.Insert(testDataSegment(1, 2, []byte("ef"), common.StreamTransport)) {
					t.Fatal("insert 2 failed")
				}
			},
			want: 6,
		},
		{
			name: "replace",
			apply: func(t *testing.T, st *segmentTree) {
				if !st.Insert(testDataSegment(1, 1, []byte("abcd"), common.StreamTransport)) {
					t.Fatal("insert failed")
				}
				if !st.Insert(testDataSegment(1, 1, []byte("ef"), common.StreamTransport)) {
					t.Fatal("replace failed")
				}
			},
			want: 2,
		},
		{
			name: "delete_min",
			apply: func(t *testing.T, st *segmentTree) {
				if !st.Insert(testDataSegment(1, 1, []byte("abcd"), common.StreamTransport)) {
					t.Fatal("insert 1 failed")
				}
				if !st.Insert(testDataSegment(1, 2, []byte("ef"), common.StreamTransport)) {
					t.Fatal("insert 2 failed")
				}
				if _, ok := st.DeleteMin(); !ok {
					t.Fatal("DeleteMin failed")
				}
			},
			want: 2,
		},
		{
			name: "delete_min_if",
			apply: func(t *testing.T, st *segmentTree) {
				if !st.Insert(testDataSegment(1, 1, []byte("abcd"), common.StreamTransport)) {
					t.Fatal("insert 1 failed")
				}
				if !st.Insert(testDataSegment(1, 2, []byte("ef"), common.StreamTransport)) {
					t.Fatal("insert 2 failed")
				}
				if _, ok := st.DeleteMinIf(func(*segment) bool { return false }); ok {
					t.Fatal("DeleteMinIf should not delete")
				}
				if seg, ok := st.DeleteMinIf(func(*segment) bool { return true }); !ok || len(seg.payload) != 4 {
					t.Fatal("DeleteMinIf failed")
				}
			},
			want: 2,
		},
		{
			name: "delete_all",
			apply: func(t *testing.T, st *segmentTree) {
				if !st.Insert(testDataSegment(1, 1, []byte("abcd"), common.StreamTransport)) {
					t.Fatal("insert failed")
				}
				st.DeleteAll()
			},
			want: 0,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			st := newSegmentTree(4)
			test.apply(t, st)
			if got := st.Bytes(); got != test.want {
				t.Errorf("Bytes() = %d, want %d", got, test.want)
			}
		})
	}
}

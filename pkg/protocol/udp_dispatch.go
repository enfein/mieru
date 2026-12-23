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
	"sync"

	"github.com/enfein/mieru/v3/pkg/cipher"
	"github.com/enfein/mieru/v3/pkg/metrics"
	"github.com/enfein/mieru/v3/pkg/protocol/serveruser"
)

var (
	udpAcceptQueueDrops = metrics.RegisterMetric("udp recovery", "AcceptQueueDrops", metrics.COUNTER)
	udpDataQueueDrops   = metrics.RegisterMetric("udp recovery", "DataQueueDrops", metrics.COUNTER)
	udpAckQueueDrops    = metrics.RegisterMetric("udp recovery", "AckQueueDrops", metrics.COUNTER)
	udpCloseQueueDrops  = metrics.RegisterMetric("udp recovery", "CloseQueueDrops", metrics.COUNTER)
)

// The replay tag is already the full endpoint string (including port and
// IPv6 zone). It also preserves string equality for wrapped net.Addrs.
// Only admitted sessions create entries. A single endpoint can use several
// credentials; keep live sessions, not snapshots of their evolving blocks.
type packetSessionIndex struct {
	mu       sync.RWMutex
	sessions map[string][]*Session
}

func (u *PacketUnderlay) indexPacketSession(s *Session) {
	key := s.RemoteAddr().String()
	idx := &u.endpoints
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.sessions == nil {
		idx.sessions = make(map[string][]*Session)
	}
	idx.sessions[key] = append(idx.sessions[key], s)
}

// RemoveSession detaches the exact registered session, never a replacement
// which reused its ID. Server admission and teardown share closeMutex.
func (u *PacketUnderlay) RemoveSession(s *Session) error {
	if u.isClient || s == nil {
		return u.baseUnderlay.RemoveSession(s)
	}
	u.closeMutex.Lock()
	defer u.closeMutex.Unlock()
	if current, ok := u.sessionMap.Load(s.id); ok {
		if current != s {
			return nil
		}
		u.endpoints.remove(s)
	}
	return u.baseUnderlay.RemoveSession(s)
}

func (idx *packetSessionIndex) remove(s *Session) {
	key := s.RemoteAddr().String()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	bucket := idx.sessions[key]
	for i, candidate := range bucket {
		if candidate != s {
			continue
		}
		last := len(bucket) - 1
		if last == 0 {
			delete(idx.sessions, key)
		} else {
			bucket[i] = bucket[last]
			bucket[last] = nil
			idx.sessions[key] = bucket[:last]
		}
		break
	}
}

func (u *PacketUnderlay) tryDecryptExistingSession(encryptedMeta []byte, endpoint string) ([]byte, cipher.BlockCipher, serveruser.Policy, bool) {
	idx := &u.endpoints
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	for _, s := range idx.sessions[endpoint] {
		p := s.block.Load()
		if p == nil {
			continue
		}
		plaintext, err := (*p).Decrypt(encryptedMeta)
		if err != nil {
			continue
		}
		var policy serveruser.Policy
		if current := s.userPolicy.Load(); current != nil {
			policy = *current
		}
		return plaintext, *p, policy, true
	}
	return nil, nil, serveruser.Policy{}, false
}

// The event loop is the only producer. Reserve room in the same FIFO for
// each direction's close retries, plus a cumulative ACK even at data
// saturation. Never ACK dropped data: the sender will retransmit it.
func (u *PacketUnderlay) dispatchPacketData(s *Session, seg *segment) {
	if u.isClient {
		u.deliverSegmentToSession(s, seg)
		return
	}
	if s.isClosed() {
		return
	}
	limit := cap(s.recvChan) - 2*closeRequestTxLimit
	drops := udpAckQueueDrops
	if !isAckProtocol(seg.Protocol()) {
		limit--
		drops = udpDataQueueDrops
	}
	if len(s.recvChan) < limit {
		select {
		case s.recvChan <- seg:
			return
		case <-u.done:
			return
		default:
		}
	}
	drops.Add(1)
}

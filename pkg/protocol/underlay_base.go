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
// along with this program.  If not, see <https://www.gnu.org/licenses/>

package protocol

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/cipher"
	"github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/metrics"
	"github.com/enfein/mieru/v3/pkg/rng"
	"github.com/enfein/mieru/v3/pkg/stderror"
)

const (
	// Number of ready sessions before they are consumed by Accept().
	sessionChanCapacity = 64

	sessionCleanInterval = 5 * time.Second
)

var (
	readOneSegmentTimeout = time.Duration(60+rng.FixedIntVH(61)) * time.Second
)

// baseUnderlay contains a partial implementation of underlay.
type baseUnderlay struct {
	isClient bool
	mtu      int
	done     chan struct{} // if the underlay is closed

	sessionMap     sync.Map      // Map<sessionID, *Session>
	readySessions  chan *Session // sessions that completed handshake and ready for consume
	trafficPattern *appctlpb.TrafficPattern

	sendMutex  sync.Mutex // protect writing data to the connection
	closeMutex sync.Mutex // protect closing the connection
	// regMutex serializes session publication with the start of underlay close.
	// It is a leaf lock (never held across session WaitGroup waits) so callers
	// that already hold closeMutex can still register sessions safely.
	regMutex sync.Mutex
	closing  bool

	// onSessionPublished is an optional test hook invoked right after a session
	// is published in sessionMap and before worker goroutines are started.
	onSessionPublished func()

	inBytes  atomic.Int64
	outBytes atomic.Int64

	// ---- client fields ----
	scheduler *ScheduleController
}

var (
	_ Underlay = &baseUnderlay{}
)

func newBaseUnderlay(isClient bool, mtu int, trafficPattern *appctlpb.TrafficPattern) *baseUnderlay {
	return &baseUnderlay{
		isClient:       isClient,
		mtu:            mtu,
		done:           make(chan struct{}),
		readySessions:  make(chan *Session, sessionChanCapacity),
		trafficPattern: trafficPattern,
		scheduler:      &ScheduleController{},
	}
}

// Accept implements net.Listener interface.
func (b *baseUnderlay) Accept() (net.Conn, error) {
	select {
	case session := <-b.readySessions:
		return session, nil
	case <-b.done:
		return nil, io.ErrClosedPipe
	}
}

// Close implements net.Listener interface. The caller must hold closeMutex lock.
func (b *baseUnderlay) Close() error {
	select {
	case <-b.done:
		return nil
	default:
	}

	b.regMutex.Lock()
	b.closing = true
	b.regMutex.Unlock()

	b.sessionMap.Range(func(k, v any) bool {
		s := v.(*Session)
		s.closeWithError(io.ErrClosedPipe)
		s.wg.Wait()
		return true
	})
	close(b.done)
	UnderlayCurrEstablished.Add(-1)
	return nil
}

// Addr implements net.Listener interface.
func (b *baseUnderlay) Addr() net.Addr {
	return common.NilNetAddr()
}

func (b *baseUnderlay) MTU() int {
	return b.mtu
}

func (b *baseUnderlay) TransportProtocol() common.TransportProtocol {
	return common.UnknownTransport
}

func (b *baseUnderlay) LocalAddr() net.Addr {
	return common.NilNetAddr()
}

func (b *baseUnderlay) RemoteAddr() net.Addr {
	return common.NilNetAddr()
}

func (b *baseUnderlay) AddSession(s *Session, remoteAddr net.Addr) error {
	return b.addSession(b, s, remoteAddr, 0)
}

// addSession validates s, initializes its underlay fields and worker WaitGroup
// count before publishing it in sessionMap, and rolls back on failure.
func (b *baseUnderlay) addSession(owner Underlay, s *Session, remoteAddr net.Addr, workerCount int) error {
	if s == nil {
		return stderror.ErrNullPointer
	}
	if s.id == 0 {
		return fmt.Errorf("session ID can't be 0")
	}
	if s.isStateAfter(sessionAttached, true) {
		return fmt.Errorf("session %d is already attached to a underlay", s.id)
	}
	if b.isClient && !s.isClient {
		return fmt.Errorf("can't add a server session to a client underlay")
	}
	if !b.isClient && s.isClient {
		return fmt.Errorf("can't add a client session to a server underlay")
	}

	s.conn = owner
	s.remoteAddr = remoteAddr
	s.transportProtocol = owner.TransportProtocol()
	if workerCount > 0 {
		s.wg.Add(workerCount)
	}

	rollback := func() {
		if workerCount > 0 {
			s.wg.Add(-workerCount)
		}
		s.conn = nil
		s.remoteAddr = nil
		s.transportProtocol = common.UnknownTransport
	}

	b.regMutex.Lock()
	if b.closing {
		b.regMutex.Unlock()
		rollback()
		return io.ErrClosedPipe
	}
	if _, loaded := b.sessionMap.LoadOrStore(s.id, s); loaded {
		b.regMutex.Unlock()
		rollback()
		return stderror.ErrAlreadyExist
	}
	if s.isClient {
		metrics.ActiveOpens.Add(1)
	} else {
		metrics.PassiveOpens.Add(1)
	}
	currEst := metrics.CurrEstablished.Add(1)
	maxConn := metrics.MaxConn.Load()
	if currEst > maxConn {
		metrics.MaxConn.Store(currEst)
	}
	b.regMutex.Unlock()
	return nil
}

func (b *baseUnderlay) RemoveSession(s *Session) error {
	if s == nil {
		return stderror.ErrNullPointer
	}
	if s.isStateBefore(sessionAttached, false) {
		return fmt.Errorf("session %d is not attached to this underlay", s.id)
	}

	b.sessionMap.Delete(s.id)
	s.closeWithError(io.ErrClosedPipe)
	s.wg.Wait()
	return nil
}

func (b *baseUnderlay) SessionCount() int {
	n := 0
	b.sessionMap.Range(func(k, v any) bool {
		n++
		return true
	})
	return n
}

func (b *baseUnderlay) SessionInfos() []*appctlpb.SessionInfo {
	res := make([]*appctlpb.SessionInfo, 0)
	b.sessionMap.Range(func(k, v any) bool {
		s := v.(*Session)
		res = append(res, s.ToSessionInfo())
		return true
	})
	return res
}

func (b *baseUnderlay) InBytes() int64 {
	return b.inBytes.Load()
}

func (b *baseUnderlay) OutBytes() int64 {
	return b.outBytes.Load()
}

func (b *baseUnderlay) RunEventLoop(ctx context.Context) error {
	return stderror.ErrUnsupported
}

func (b *baseUnderlay) Scheduler() *ScheduleController {
	return b.scheduler
}

func (b *baseUnderlay) Done() chan struct{} {
	return b.done
}

// deliverSegmentToSession blocks for live sessions to preserve back pressure,
// but returns when the session or underlay has been closed.
func (b *baseUnderlay) deliverSegmentToSession(s *Session, seg *segment) bool {
	select {
	case s.recvChan <- seg:
		return true
	case <-s.closedChan:
		return false
	case <-b.done:
		return false
	}
}

// validateNewServerSessionSegment enforces the only protocol that may create a
// server session.
func validateNewServerSessionSegment(seg *segment) error {
	if seg == nil || seg.metadata == nil {
		return fmt.Errorf("new server session segment is nil")
	}
	ss, ok := seg.metadata.(*sessionStruct)
	if !ok || ss.Protocol() != openSessionRequest {
		return fmt.Errorf("protocol %v can't create a server session", seg.metadata.Protocol())
	}
	if ss.sessionID == 0 {
		return fmt.Errorf("reserved session ID %d is used", ss.sessionID)
	}
	return nil
}

// validateServerSegmentDirection rejects protocols that can only be sent by a
// server.
func validateServerSegmentDirection(seg *segment) error {
	if seg == nil || seg.metadata == nil {
		return fmt.Errorf("server segment is nil")
	}
	switch seg.metadata.Protocol() {
	case openSessionRequest,
		closeSessionRequest,
		closeSessionResponse,
		dataClientToServer,
		dataClientToServerLowEntropy,
		ackClientToServer:
		return nil
	default:
		return fmt.Errorf("protocol %v has the wrong direction for a server", seg.metadata.Protocol())
	}
}

// encodeLowEntropyEncryptedPayload encodes the ciphertext body with
// low entropy padding. The trailing AEAD tag is not changed.
func encodeLowEntropyEncryptedPayload(encryptedPayload []byte, das *dataAckStruct) ([]byte, error) {
	if das == nil {
		return nil, stderror.ErrNullPointer
	}
	extractedPayloadLen := int(das.extractedPayloadLen)
	expectedEncryptedLen := extractedPayloadLen + cipher.DefaultOverhead
	if len(encryptedPayload) != expectedEncryptedLen {
		return nil, fmt.Errorf("encrypted payload length is %d, want %d", len(encryptedPayload), expectedEncryptedLen)
	}
	encodedBody, err := encodeLowEntropyPayload(
		encryptedPayload[:extractedPayloadLen],
		appctlpb.LowEntropyMode(das.lowEntropyMode),
		das.lowEntropyMask,
		appctlpb.LowEntropyMaskRotation(das.lowEntropyMaskRotation),
	)
	if err != nil {
		return nil, err
	}
	if len(encodedBody) != int(das.payloadLen) {
		return nil, fmt.Errorf("encoded payload length is %d, want %d", len(encodedBody), das.payloadLen)
	}
	wirePayload := make([]byte, 0, len(encodedBody)+cipher.DefaultOverhead)
	wirePayload = append(wirePayload, encodedBody...)
	wirePayload = append(wirePayload, encryptedPayload[extractedPayloadLen:]...)
	return wirePayload, nil
}

// decodeLowEntropyEncryptedPayload removes low entropy padding from the
// encrypted payload body and appends the original AEAD tag unchanged.
func decodeLowEntropyEncryptedPayload(encryptedPayload []byte, das *dataAckStruct) ([]byte, error) {
	if das == nil {
		return nil, stderror.ErrNullPointer
	}
	if err := validateLowEntropyDataAckMetadata(das); err != nil {
		return nil, err
	}
	wirePayloadLen := int(das.payloadLen) + cipher.DefaultOverhead
	if len(encryptedPayload) != wirePayloadLen {
		return nil, fmt.Errorf("low entropy encrypted payload length is %d, want %d", len(encryptedPayload), wirePayloadLen)
	}

	decodedBody, err := decodeLowEntropyPayload(
		encryptedPayload[:das.payloadLen],
		int(das.extractedPayloadLen),
		appctlpb.LowEntropyMode(das.lowEntropyMode),
		das.lowEntropyMask,
		appctlpb.LowEntropyMaskRotation(das.lowEntropyMaskRotation),
	)
	if err != nil {
		return nil, err
	}
	reconstructed := make([]byte, 0, len(decodedBody)+cipher.DefaultOverhead)
	reconstructed = append(reconstructed, decodedBody...)
	reconstructed = append(reconstructed, encryptedPayload[das.payloadLen:]...)
	return reconstructed, nil
}

// prepareLowEntropyDataAckForSend verifies the stable per-segment metadata and
// generates the fresh half-mask used by this wire transmission.
func prepareLowEntropyDataAckForSend(das *dataAckStruct, plaintextPayloadLen int) error {
	if das == nil {
		return stderror.ErrNullPointer
	}
	if !isLowEntropyProtocol(das.Protocol()) {
		return fmt.Errorf("protocol %d is not low entropy data", das.Protocol())
	}
	if plaintextPayloadLen != int(das.extractedPayloadLen) {
		return fmt.Errorf("plaintext payload length is %d, want %d", plaintextPayloadLen, das.extractedPayloadLen)
	}
	mode := appctlpb.LowEntropyMode(das.lowEntropyMode)
	expectedPayloadLen, err := lowEntropyEncodedPayloadLen(plaintextPayloadLen, mode)
	if err != nil {
		return err
	}
	if das.payloadLen != expectedPayloadLen {
		return fmt.Errorf("low entropy payload length is %d, want %d", das.payloadLen, expectedPayloadLen)
	}
	rotation := appctlpb.LowEntropyMaskRotation(das.lowEntropyMaskRotation)
	if !isValidLowEntropyRotation(rotation) {
		return fmt.Errorf("invalid low entropy mask rotation %d", rotation)
	}
	das.lowEntropyMask, err = newLowEntropyHalfMask(mode)
	if err != nil {
		return err
	}
	return validateLowEntropyDataAckMetadata(das)
}

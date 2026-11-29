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
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	mrand "math/rand"
	"net"
	"sync"
	"sync/atomic"
	"time"

	apicommon "github.com/enfein/mieru/v3/apis/common"
	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/cipher"
	"github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/congestion"
	"github.com/enfein/mieru/v3/pkg/log"
	"github.com/enfein/mieru/v3/pkg/mathext"
	"github.com/enfein/mieru/v3/pkg/metrics"
	"github.com/enfein/mieru/v3/pkg/protocol/serveruser"
	"github.com/enfein/mieru/v3/pkg/stderror"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// Buffer some segments before blocking the underlay input loop.
	segmentChanCapacity = 256

	// Maximum number of segments in a queue or buffer.
	segmentTreeCapacity = 4096

	// Use a smaller number in sendQueue to produce earlier write backpressure.
	segmentSendQueueTreeCapacity = 1024

	minWindowSize = 16
	maxWindowSize = segmentTreeCapacity

	sessionHeartbeatInterval = 5 * time.Second
	sessionHeartbeatJitterMs = 1000

	// minOutputInterval is the minimum interval between two output loops.
	minOutputInterval = 1 * time.Millisecond

	// backPressureDelay is a short sleep to add back pressure
	// to the writer.
	backPressureDelay = 100 * time.Microsecond

	// packetAckDelay is the maximum time the packet transport waits before it
	// acknowledges received data. Segments received within this window
	// share a single ACK, which bounds the ACK rate.
	packetAckDelay = 1 * time.Millisecond

	// retransmissionCheckDelay is the time to wait before the first
	// retransmission check after new segments are sent into an empty
	// send buffer.
	retransmissionCheckDelay = 10 * time.Millisecond

	// Number of ack to trigger early retransmission.
	earlyRetransmission = 3
	// Maximum number of early retransmission attempt.
	earlyRetransmissionLimit = 1
	// Send timeout back off multiplier.
	txTimeoutBackOff = 1.5
	// Maximum back off duration.
	maxBackOffDuration = 10 * time.Second

	// Maximum transmissions of closeSessionRequest after all prior segments are acknowledged.
	closeRequestTxLimit = 5
	// Minimum transmissions of an unacknowledged segment before a closing session times out on stall.
	closeDataTxLimit = 5
	// Maximum time without cumulative ACK progress after Close() before aborting drain.
	closeDrainStallTimeout = 5 * time.Second

	// Bounds on how long a packet receiver waits for missing segments before a received closeSessionRequest.
	minRemoteCloseGracePeriod     = 200 * time.Millisecond
	defaultRemoteCloseGracePeriod = 500 * time.Millisecond
	maxRemoteCloseGracePeriod     = 2 * time.Second
)

type sessionState int32

const (
	sessionInit        sessionState = 0
	sessionAttached    sessionState = 1
	sessionEstablished sessionState = 2
	sessionClosed      sessionState = 3
)

func (ss sessionState) String() string {
	switch ss {
	case sessionInit:
		return "INITIALIZED"
	case sessionAttached:
		return "ATTACHED"
	case sessionEstablished:
		return "ESTABLISHED"
	case sessionClosed:
		return "CLOSED"
	default:
		return "UNKNOWN"
	}
}

type Session struct {
	conn  Underlay                           // underlay connection
	block atomic.Pointer[cipher.BlockCipher] // cipher to decrypt data
	clock common.Clock

	id                uint32                   // session ID number
	isClient          bool                     // if this session is owned by client
	mtu               int                      // Underlay maxinum transmission unit
	transportProtocol common.TransportProtocol // transport protocol of underlay connection
	remoteAddr        net.Addr                 // specify remote network address, used by UDP
	state             atomic.Int32             // session state
	status            statusCode               // session status

	trafficPattern *appctlpb.TrafficPattern

	ready                 chan struct{} // indicate the session is ready to use
	closeInitiated        atomic.Bool   // guard initiating local Close() or shutdown once
	closeRequested        atomic.Bool   // local Close() or shutdown has been initiated
	closingOnce           sync.Once     // guard closing closingChan
	closingChan           chan struct{} // closed as soon as local Close() or shutdown starts
	abortRequested        atomic.Bool   // abortive close has been initiated
	finalizeOnce          sync.Once     // guard terminal session teardown
	closedChan            chan struct{} // indicate the session transport is completely closed
	hasCloseRequestSeq    atomic.Bool   // whether closeRequestSeq has been assigned
	closeRequestSeq       atomic.Uint32 // sequence number assigned to closeSessionRequest
	closeRequestSent      atomic.Bool   // whether closeSessionRequest has been sent
	lastCloseProgressTime atomic.Int64  // last cumulative ACK progress while closing, in microseconds since Unix epoch
	remoteCloseRequested  atomic.Bool   // whether peer sent closeSessionRequest on packet transport
	remoteCloseDone       atomic.Bool   // guard finishing remote close once
	remoteCloseSeq        atomic.Uint32 // sequence number carried by peer closeSessionRequest
	remoteCloseStatus     atomic.Uint32 // status code carried by peer closeSessionRequest
	remoteCloseDeadline   atomic.Int64  // deadline to receive missing segments before remoteCloseSeq, in microseconds since Unix epoch
	readDeadline          atomic.Int64  // read deadline, in microseconds since Unix epoch
	writeDeadline         atomic.Int64  // write deadline, in microseconds since Unix epoch
	inputHasErr           atomic.Bool   // input has error
	inputErr              chan error    // this channel is closed when input has error
	outputHasErr          atomic.Bool   // output has error
	outputErr             chan error    // this channel is closed when output has error

	sendQueue *segmentTree  // segments waiting to send
	sendBuf   *segmentTree  // segments sent but not acknowledged
	recvBuf   *segmentTree  // segments received but acknowledge is not sent
	recvQueue *segmentTree  // segments waiting to be read by application
	recvChan  chan *segment // channel to receive segments from underlay

	packetOutputWakeup chan struct{} // channel to wake up the packet output loop

	nextSend               atomic.Uint32 // next sequence number to send a segment
	nextRecv               atomic.Uint32 // next sequence number to receive
	lastSend               atomic.Uint32 // last segment sequence number sent
	lastRXTime             atomic.Int64  // last timestamp when a segment is received, in microseconds since Unix epoch
	lastTXTime             atomic.Int64  // last timestamp when a segment is sent, in microseconds since Unix epoch
	heartbeatJitter        time.Duration // random jitter added to heartbeat interval to break periodic pattern
	nextRetransmissionTime atomic.Int64  // time that need to retransmit a segment in sendBuf, in microseconds since Unix epoch
	ackOnDataRecv          atomic.Bool   // whether ack should be sent due to receive of new data
	ackDeadline            atomic.Int64  // time to send the pending ack requested by ackOnDataRecv, in microseconds since Unix epoch
	unreadBuf              []byte        // payload removed from the recvQueue that haven't been read by application

	rttStat            *congestion.RTTStats
	cubicSendAlgorithm *congestion.CubicSendAlgorithm
	remoteWindowSize   atomic.Uint32

	wg    sync.WaitGroup
	rLock sync.Mutex // serialize application read
	wLock sync.Mutex // serialize application write
	oLock sync.Mutex // serialize the output sequence

	// ---- client fields ----
	openSessionRequestSent atomic.Bool // whether open session request has been sent

	// ---- server fields ----
	userName                  atomic.Pointer[string]            // user that owns this session
	userPolicy                atomic.Pointer[serveruser.Policy] // matched immutable policy snapshot
	pendingServerUserPolicies map[string]serveruser.Policy      // policy of all users; released after user identity is known
	clientUseLowEntropy       atomic.Bool                       // whether the server received low entropy data from client
	uploadBytes               atomic.Pointer[metrics.Metric]    // number of bytes from client to server
	downloadBytes             atomic.Pointer[metrics.Metric]    // number of bytes from server to client
}

var (
	// Session implements net.Conn interface.
	_ net.Conn = (*Session)(nil)

	// Session implements UserContext interface.
	_ apicommon.UserContext = (*Session)(nil)
)

// NewSession creates a new session.
func NewSession(id uint32, isClient bool, mtu int, users map[string]*appctlpb.User, trafficPattern *appctlpb.TrafficPattern) *Session {
	return newSessionWithServerUserPolicy(id, isClient, mtu, serveruser.Policy{}, serveruser.BuildPolicies(users), trafficPattern)
}

func newSessionWithServerUserPolicy(
	id uint32,
	isClient bool,
	mtu int,
	policy serveruser.Policy,
	pendingPolicies map[string]serveruser.Policy,
	trafficPattern *appctlpb.TrafficPattern,
) *Session {
	rttStat := congestion.NewRTTStats()
	rttStat.SetMaxAckDelay(packetAckDelay)
	rttStat.SetRTOMultiplier(txTimeoutBackOff)
	s := &Session{
		conn:                      nil,
		block:                     atomic.Pointer[cipher.BlockCipher]{},
		id:                        id,
		isClient:                  isClient,
		mtu:                       mtu,
		status:                    statusOK,
		pendingServerUserPolicies: pendingPolicies,
		trafficPattern:            trafficPattern,
		ready:                     make(chan struct{}),
		closingChan:               make(chan struct{}),
		closedChan:                make(chan struct{}),
		inputErr:                  make(chan error),
		outputErr:                 make(chan error),
		sendQueue:                 newSegmentTree(segmentSendQueueTreeCapacity),
		sendBuf:                   newSegmentTree(segmentTreeCapacity),
		recvBuf:                   newSegmentTree(segmentTreeCapacity),
		recvQueue:                 newSegmentTree(segmentTreeCapacity),
		recvChan:                  make(chan *segment, segmentChanCapacity),
		packetOutputWakeup:        make(chan struct{}, 1),
		rttStat:                   rttStat,
		cubicSendAlgorithm:        congestion.NewCubicSendAlgorithm(minWindowSize, maxWindowSize),
	}
	now := s.clock.Now().UnixMicro()
	s.lastRXTime.Store(now)
	s.lastTXTime.Store(now)
	s.lastCloseProgressTime.Store(now)
	s.heartbeatJitter = randomHeartbeatJitter()
	s.remoteWindowSize.Store(minWindowSize)
	if policy.Name() != "" {
		s.userPolicy.Store(&policy)
	}
	return s
}

// ---------- PUBLIC METHODS ----------

func (s *Session) String() string {
	if s.conn == nil {
		return fmt.Sprintf("Session{id=%v}", s.id)
	}
	return fmt.Sprintf("Session{id=%v, local=%v, remote=%v}", s.id, s.LocalAddr(), s.RemoteAddr())
}

// Read lets a user to read data from receive queue.
// Read is allowed even after the session has been closed.
func (s *Session) Read(b []byte) (n int, err error) {
	s.rLock.Lock()
	defer s.rLock.Unlock()
	defer func() {
		s.readDeadline.Store(0)
	}()
	if len(b) == 0 {
		return 0, nil
	}

	if log.IsLevelEnabled(log.TraceLevel) {
		log.Tracef("%v trying to read %d bytes", s, len(b))
	}

	// Stop reading when deadline is reached.
	var timeC <-chan time.Time
	if readDeadline := s.readDeadline.Load(); readDeadline != 0 {
		timeC = time.After(time.Until(time.UnixMicro(readDeadline)))
	}

	for {
		// Read remaining data that application left last time.
		if len(s.unreadBuf) > 0 {
			copied := copy(b[n:], s.unreadBuf)
			n += copied
			if copied == len(s.unreadBuf) {
				s.unreadBuf = nil
			} else {
				s.unreadBuf = s.unreadBuf[copied:]
			}
			if n == len(b) || len(s.unreadBuf) > 0 {
				break
			}
		}

		if s.recvQueue.Len() > 0 {
			// Read segments from recv queue.
			seg, ok := s.recvQueue.DeleteMin()
			if !ok {
				continue
			}
			if s.isClient && seg.metadata.Protocol() == openSessionResponse && s.isState(sessionAttached) {
				s.forwardStateTo(sessionEstablished)
			}
			copied := copy(b[n:], seg.payload)
			n += copied
			if copied < len(seg.payload) {
				s.unreadBuf = seg.payload[copied:]
			}
			if n == len(b) {
				break
			}
		} else {
			if n > 0 {
				break
			}
			if s.inputHasErr.Load() {
				if s.recvQueue.Len() > 0 {
					continue
				}
				return 0, io.ErrUnexpectedEOF
			}

			// recvQueue is empty and we haven't read anything.
			// Wait for incoming segments to fill the recvQueue.
			select {
			case <-s.inputErr:
				if s.recvQueue.Len() > 0 {
					continue
				}
				return 0, io.ErrUnexpectedEOF
			case <-s.closingChan:
				if s.recvQueue.Len() > 0 {
					continue
				}
				if s.inputHasErr.Load() {
					return 0, io.ErrUnexpectedEOF
				}
				return 0, io.EOF
			case <-s.closedChan:
				if s.recvQueue.Len() > 0 {
					continue
				}
				if s.inputHasErr.Load() {
					return 0, io.ErrUnexpectedEOF
				}
				return 0, io.EOF
			case <-timeC:
				return 0, stderror.ErrTimeout
			case <-s.recvQueue.chanNotEmptyEvent:
				// New segments are ready to read.
			}
		}
	}

	if log.IsLevelEnabled(log.TraceLevel) {
		log.Tracef("%v read %d bytes", s, n)
	}
	if m := s.uploadBytes.Load(); !s.isClient && m != nil {
		(*m).Add(int64(n))
	}
	return n, nil
}

// Write stores the data to send queue.
func (s *Session) Write(b []byte) (n int, err error) {
	s.wLock.Lock()
	defer s.wLock.Unlock()

	if s.closeInitiated.Load() || s.closeRequested.Load() {
		return 0, io.ErrClosedPipe
	}

	if s.isStateBefore(sessionAttached, false) {
		return 0, fmt.Errorf("%v is not ready for Write()", s)
	}
	if s.isStateAfter(sessionClosed, true) {
		return 0, io.ErrClosedPipe
	}
	defer func() {
		s.writeDeadline.Store(0)
	}()

	// Before the first write, client needs to send open session request.
	// Open session request is sent only once. Underlay may retry if the packet is lost.
	if s.isClient && s.isState(sessionAttached) && !s.openSessionRequestSent.Swap(true) {
		s.oLock.Lock()
		seg := &segment{
			metadata: &sessionStruct{
				baseStruct: baseStruct{
					protocol: uint8(openSessionRequest),
				},
				sessionID: s.id,
				seq:       s.nextSend.Load(),
			},
			transport: s.transportProtocol,
		}
		s.nextSend.Add(1)
		// Low entropy metadata doesn't fit in a session-control message.
		// Do not piggyback when low entropy is enabled.
		_, _, sendLowEntropy := s.lowEntropySendConfig()
		if !sendLowEntropy && len(b) <= MaxSessionOpenPayload {
			seg.metadata.(*sessionStruct).payloadLen = uint16(len(b))
			seg.payload = make([]byte, len(b))
			copy(seg.payload, b)
		}
		if log.IsLevelEnabled(log.TraceLevel) {
			log.Tracef("%v writing %d bytes with open session request", s, len(seg.payload))
		}
		if !s.sendQueue.Insert(seg) {
			s.oLock.Unlock()
			return 0, fmt.Errorf("insert %v to send queue failed", seg)
		} else {
			s.oLock.Unlock()
		}
		if len(seg.payload) > 0 {
			return len(seg.payload), nil
		}
	}

	if log.IsLevelEnabled(log.TraceLevel) {
		log.Tracef("%v writing %d bytes", s, n)
	}
	for len(b) > 0 {
		sizeToSend := mathext.Min(len(b), maxPDU)
		if sent, err := s.writeChunk(b[:sizeToSend]); sent == 0 || err != nil {
			return n, err
		}
		b = b[sizeToSend:]
		n += sizeToSend
	}
	if log.IsLevelEnabled(log.TraceLevel) {
		log.Tracef("%v wrote %d bytes", s, n)
	}
	if m := s.downloadBytes.Load(); !s.isClient && m != nil {
		(*m).Add(int64(n))
	}
	return n, nil
}

// Close terminates the session.
func (s *Session) Close() error {
	return s.closeWithError(nil)
}

func (s *Session) LocalAddr() net.Addr {
	if s.conn != nil {
		return s.conn.LocalAddr()
	}
	return common.NilNetAddr()
}

func (s *Session) RemoteAddr() net.Addr {
	if !common.IsNilNetAddr(s.remoteAddr) {
		return s.remoteAddr
	}
	if s.conn != nil {
		return s.conn.RemoteAddr()
	}
	return common.NilNetAddr()
}

// SetDeadline implements net.Conn.
func (s *Session) SetDeadline(t time.Time) error {
	micros := t.UnixMicro()
	if t.IsZero() {
		micros = 0
	}
	s.readDeadline.Store(micros)
	s.writeDeadline.Store(micros)
	return nil
}

// SetReadDeadline implements net.Conn.
func (s *Session) SetReadDeadline(t time.Time) error {
	micros := t.UnixMicro()
	if t.IsZero() {
		micros = 0
	}
	s.readDeadline.Store(micros)
	return nil
}

// SetWriteDeadline implements net.Conn.
func (s *Session) SetWriteDeadline(t time.Time) error {
	micros := t.UnixMicro()
	if t.IsZero() {
		micros = 0
	}
	s.writeDeadline.Store(micros)
	return nil
}

// UserName returns the user that owns this session,
// only if this is a server session.
func (s *Session) UserName() string {
	if p := s.userName.Load(); p != nil {
		return *p
	}
	return ""
}

// ToSessionInfo creates related SessionInfo protobuf object.
func (s *Session) ToSessionInfo() *appctlpb.SessionInfo {
	info := &appctlpb.SessionInfo{
		Id:         proto.String(fmt.Sprintf("%d", s.id)),
		LocalAddr:  proto.String("-"),
		RemoteAddr: proto.String("-"),
		State:      proto.String(sessionState(s.state.Load()).String()),
		RecvQ:      proto.Uint32(uint32(s.recvQueue.Len())),
		RecvBuf:    proto.Uint32(uint32(s.recvBuf.Len())),
		SendQ:      proto.Uint32(uint32(s.sendQueue.Len())),
		SendBuf:    proto.Uint32(uint32(s.sendBuf.Len())),
	}
	if s.conn != nil {
		info.LocalAddr = proto.String(s.conn.LocalAddr().String())
		info.RemoteAddr = proto.String(s.conn.RemoteAddr().String())
		if _, ok := s.conn.(*StreamUnderlay); ok {
			info.Protocol = proto.String("TCP")
			lastRXTime := time.UnixMicro(s.lastRXTime.Load())
			info.LastRecvTime = &timestamppb.Timestamp{
				Seconds: lastRXTime.Unix(),
				Nanos:   int32(lastRXTime.Nanosecond()),
			}
			// TCP info.LastRecvSeq is not available.
		} else if _, ok := s.conn.(*PacketUnderlay); ok {
			info.Protocol = proto.String("UDP")
			lastRXTime := time.UnixMicro(s.lastRXTime.Load())
			info.LastRecvTime = &timestamppb.Timestamp{
				Seconds: lastRXTime.Unix(),
				Nanos:   int32(lastRXTime.Nanosecond()),
			}
			info.LastRecvSeq = proto.Uint32(uint32(mathext.Max(0, int(s.nextRecv.Load())-1)))
		} else {
			info.Protocol = proto.String("UNKNOWN")
		}
		lastTXTime := time.UnixMicro(s.lastTXTime.Load())
		info.LastSendTime = &timestamppb.Timestamp{
			Seconds: lastTXTime.Unix(),
			Nanos:   int32(lastTXTime.Nanosecond()),
		}
		info.LastSendSeq = proto.Uint32(uint32(mathext.Max(0, int(s.nextSend.Load())-1)))
	}
	return info
}

// ---------- STATE CHANGE ----------

func (s *Session) isState(target sessionState) bool {
	return sessionState(s.state.Load()) == target
}

func (s *Session) isStateBefore(target sessionState, include bool) bool {
	state := sessionState(s.state.Load())
	if include {
		return state <= target
	} else {
		return state < target
	}
}

func (s *Session) isStateAfter(target sessionState, include bool) bool {
	state := sessionState(s.state.Load())
	if include {
		return state >= target
	} else {
		return state > target
	}
}

func (s *Session) forwardStateTo(next sessionState) {
	for {
		old := s.state.Load()
		if int32(next) <= old {
			return
		}
		if s.state.CompareAndSwap(old, int32(next)) {
			if log.IsLevelEnabled(log.TraceLevel) {
				log.Tracef("%v %v => %v", s, sessionState(old), next)
			}
			return
		}
	}
}

func (s *Session) isClientPacketSessionOpening() bool {
	return s.isClient && s.transportProtocol == common.PacketTransport && s.isState(sessionAttached)
}

func (s *Session) isClientPacketSessionOpenResponse(seg *segment) bool {
	return s.isClientPacketSessionOpening() && seg.Protocol() == openSessionResponse
}

func (s *Session) isClientPacketSessionOpenedByData(seg *segment) bool {
	return s.isClientPacketSessionOpening() && isDataProtocol(seg.Protocol())
}

// ---------- INPUT ----------

func (s *Session) runInputLoop(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.closedChan:
			return nil
		case seg := <-s.recvChan:
			if err := s.input(seg); err != nil {
				err = fmt.Errorf("input() failed: %w", err)
				log.Debugf("%v %v", s, err)
				if s.inputHasErr.CompareAndSwap(false, true) {
					close(s.inputErr)
				}
				s.closeWithError(err)
				return err
			}
		}
	}
}

// input reads incoming packets from network and assemble
// them in the receive buffer and receive queue.
func (s *Session) input(seg *segment) error {
	protocol := seg.Protocol()
	if s.isClient {
		if protocol != openSessionResponse && protocol != dataServerToClient && protocol != dataServerToClientLowEntropy && protocol != ackServerToClient && protocol != closeSessionRequest && protocol != closeSessionResponse {
			return stderror.ErrInvalidArgument
		}
	} else {
		if protocol != openSessionRequest && protocol != dataClientToServer && protocol != dataClientToServerLowEntropy && protocol != ackClientToServer && protocol != closeSessionRequest && protocol != closeSessionResponse {
			return stderror.ErrInvalidArgument
		}
	}

	if seg.block != nil {
		// Validate cipher block user name is consistent.
		if s.block.Load() != nil {
			prevUserName := (*s.block.Load()).BlockContext().UserName
			nextUserName := seg.block.BlockContext().UserName
			if prevUserName == "" {
				panic(fmt.Sprintf("%v cipher block user name is not set", s))
			}
			if nextUserName == "" {
				panic(fmt.Sprintf("%v cipher block user name is not set", seg))
			}
			if prevUserName != nextUserName {
				panic(fmt.Sprintf("%v cipher block user name %q is different from %v cipher block user name %q", s, prevUserName, seg, nextUserName))
			}
		}

		s.block.Store(&seg.block)
		if !s.isClient {
			policy := seg.serverUserPolicy
			if policy.Name() == "" && s.pendingServerUserPolicies != nil {
				policy = s.pendingServerUserPolicies[seg.block.BlockContext().UserName]
			}
			s.pendingServerUserPolicies = nil
			if current := s.userPolicy.Load(); current != nil {
				if current.Name() != seg.block.BlockContext().UserName {
					panic(fmt.Sprintf("%v user policy name %q differs from cipher user name %q", s, current.Name(), seg.block.BlockContext().UserName))
				}
				if policy.Name() != "" && current.Name() != policy.Name() {
					panic(fmt.Sprintf("%v retained user policy name %q differs from segment user policy name %q", s, current.Name(), policy.Name()))
				}
			} else if policy.Name() != "" {
				if policy.Name() != seg.block.BlockContext().UserName {
					panic(fmt.Sprintf("%v user policy name %q differs from cipher user name %q", s, policy.Name(), seg.block.BlockContext().UserName))
				}
				s.userPolicy.Store(&policy)
			}
		}
		if s.UserName() == "" && seg.block.BlockContext().UserName != "" {
			userName := seg.block.BlockContext().UserName
			s.userName.Store(&userName)
		}

		// Register server per user metrics. The application may already be
		// reading and writing the session in another goroutine: the server's
		// Accept can return before the input loop gets here.
		if !s.isClient {
			if s.uploadBytes.Load() == nil {
				m := metrics.RegisterMetric(fmt.Sprintf(metrics.UserMetricGroupFormat, (*s.block.Load()).BlockContext().UserName), metrics.UserMetricUploadBytes, metrics.COUNTER_TIME_SERIES)
				s.uploadBytes.Store(&m)
			}
			if s.downloadBytes.Load() == nil {
				m := metrics.RegisterMetric(fmt.Sprintf(metrics.UserMetricGroupFormat, (*s.block.Load()).BlockContext().UserName), metrics.UserMetricDownloadBytes, metrics.COUNTER_TIME_SERIES)
				s.downloadBytes.Store(&m)
			}
		}
	}

	s.lastRXTime.Store(s.clock.Now().UnixMicro())
	if !s.isClient && protocol == dataClientToServerLowEntropy {
		s.clientUseLowEntropy.Store(true)
	}
	if protocol == openSessionRequest || protocol == openSessionResponse || isDataProtocol(protocol) {
		if err := s.inputData(seg); err != nil {
			return err
		}
		// In UDP transport, to relax packet sequence requirement, client considers session as established when
		// 1. the server sends an explicit openSessionResponse, or
		// 2. the server sends a data segment which implies the session is established at the server side
		if s.isClientPacketSessionOpenResponse(seg) || s.isClientPacketSessionOpenedByData(seg) {
			if s.closeRequested.Load() {
				s.lastCloseProgressTime.Store(s.clock.Now().UnixMicro())
			}
			s.forwardStateTo(sessionEstablished)
			s.wakePacketOutput()
		}
		return nil
	} else if isAckProtocol(protocol) {
		return s.inputAck(seg)
	} else if protocol == closeSessionRequest || protocol == closeSessionResponse {
		return s.inputClose(seg)
	}
	return nil
}

func (s *Session) inputData(seg *segment) error {
	switch s.transportProtocol {
	case common.StreamTransport:
		// Deliver the segment directly to recvQueue.
		if s.waitForRecvQueueSpace() {
			if !s.recvQueue.Insert(seg) {
				return fmt.Errorf("inputData() failed: insert %v to receive queue failed", seg)
			}
		}
	case common.PacketTransport:
		// Delete all previous acknowledged segments from sendBuf.
		das, ok := seg.metadata.(*dataAckStruct)
		if ok {
			unAckSeq := das.unAckSeq
			ackProgress := false
			for {
				seg2, deleted := s.sendBuf.DeleteMinIf(func(iter *segment) bool {
					if iter.Protocol() == closeSessionRequest {
						return false
					}
					seq, _ := iter.Seq()
					return seq < unAckSeq
				})
				if !deleted {
					break
				}
				ackProgress = true
				s.rttStat.UpdateRTT(time.Duration(s.clock.Now().UnixMicro()-seg2.txTime) * time.Microsecond)
				s.cubicSendAlgorithm.OnAck()
			}
			prevWindow := s.remoteWindowSize.Swap(uint32(das.windowSize))
			if s.closeRequested.Load() && (ackProgress || (prevWindow == 0 && das.windowSize > 0)) {
				s.lastCloseProgressTime.Store(s.clock.Now().UnixMicro())
			}
		}
		if s.sendQueue.Len() > 0 {
			s.wakePacketOutput()
		}

		// Deliver the segment to recvBuf.
		s.requestPacketAck()
		if s.receiveWindowSize() <= 0 {
			if log.IsLevelEnabled(log.TraceLevel) {
				log.Tracef("%v dropped %v because the receive window size is 0", s, seg)
			}
			return nil
		}
		if !s.recvBuf.Insert(seg) {
			if log.IsLevelEnabled(log.TraceLevel) {
				log.Tracef("%v dropped %v because insert to receive buffer failed", s, seg)
			}
			return nil
		}

		// Move segments from recvBuf to recvQueue.
		prevNextRecv := s.nextRecv.Load()
		if s.waitForRecvQueueSpace() {
			if err := s.moveRecvBufToRecvQueue(); err != nil {
				return fmt.Errorf("inputData() failed: %w", err)
			}
		}
		// Make sure the segments moved to recvQueue are acknowledged,
		// even if an ACK was sent while they were being processed.
		s.requestPacketAck()
		if s.remoteCloseRequested.Load() {
			targetSeq := s.remoteCloseTargetSeq(s.remoteCloseSeq.Load())
			if segSeq, err := seg.Seq(); err == nil && segSeq < math.MaxUint32 {
				targetSeq = mathext.Max(targetSeq, segSeq+1)
			}
			if targetSeq > s.remoteCloseSeq.Load() {
				s.remoteCloseSeq.Store(targetSeq)
			}
			curNextRecv := s.nextRecv.Load()
			if curNextRecv >= targetSeq {
				s.finishRemoteClose(false)
				return nil
			}
			if curNextRecv > prevNextRecv {
				s.remoteCloseDeadline.Store(s.clock.Now().UnixMicro() + s.remoteCloseGracePeriod().Microseconds())
				s.wakePacketOutput()
			}
		}
	default:
		return fmt.Errorf("unsupported transport protocol %v", s.transportProtocol)
	}

	if !s.isClient && seg.metadata.Protocol() == openSessionRequest {
		if s.isState(sessionAttached) {
			// Server needs to send open session response.
			// Check user quota if we can identify the user.
			s.oLock.Lock()
			if userName := s.UserName(); userName != "" {
				quotaOK, err := s.checkQuota(userName)
				if err != nil {
					log.Debugf("%v checkQuota() failed: %v", s, err)
				}
				if !quotaOK {
					s.status = statusQuotaExhausted
					log.Debugf("Closing %v because user %s used all the quota", s, userName)
					s.oLock.Unlock()
					s.Close()
					return nil
				}
			}
			seg4 := &segment{
				metadata: &sessionStruct{
					baseStruct: baseStruct{
						protocol: uint8(openSessionResponse),
					},
					sessionID: s.id,
					seq:       s.nextSend.Load(),
				},
				transport: s.transportProtocol,
			}
			s.nextSend.Add(1)
			if log.IsLevelEnabled(log.TraceLevel) {
				log.Tracef("%v writing open session response", s)
			}
			if !s.sendQueue.Insert(seg4) {
				s.oLock.Unlock()
				return fmt.Errorf("inputData() failed: insert %v to send queue failed", seg4)
			} else {
				s.oLock.Unlock()
				s.forwardStateTo(sessionEstablished)
			}
		}
	}
	return nil
}

func (s *Session) inputAck(seg *segment) error {
	switch s.transportProtocol {
	case common.StreamTransport:
		// Do nothing when receive ACK from TCP protocol.
		return nil
	case common.PacketTransport:
		// Delete all previous acknowledged segments from sendBuf.
		das := seg.metadata.(*dataAckStruct)
		unAckSeq := das.unAckSeq
		ackProgress := false
		for {
			seg2, deleted := s.sendBuf.DeleteMinIf(func(iter *segment) bool {
				if iter.Protocol() == closeSessionRequest {
					return false
				}
				seq, _ := iter.Seq()
				return seq < unAckSeq
			})
			if !deleted {
				break
			}
			ackProgress = true
			s.rttStat.UpdateRTT(time.Duration(s.clock.Now().UnixMicro()-seg2.txTime) * time.Microsecond)
			s.cubicSendAlgorithm.OnAck()
		}
		prevWindow := s.remoteWindowSize.Swap(uint32(das.windowSize))
		if s.closeRequested.Load() && (ackProgress || (prevWindow == 0 && das.windowSize > 0)) {
			s.lastCloseProgressTime.Store(s.clock.Now().UnixMicro())
		}

		// Update acknowledge count.
		earlyRetransmitReady := false
		s.sendBuf.Ascend(func(iter *segment) bool {
			seq, _ := iter.Seq()
			if seq > unAckSeq {
				return false
			}
			if seq == unAckSeq {
				iter.ackCount++
				if iter.ackCount >= earlyRetransmission && iter.txCount <= earlyRetransmissionLimit {
					earlyRetransmitReady = true
				}
			}
			return true
		})
		if earlyRetransmitReady {
			s.nextRetransmissionTime.Store(0)
			s.wakePacketOutput()
		} else if s.sendQueue.Len() > 0 {
			s.wakePacketOutput()
		}
		return nil
	default:
		return fmt.Errorf("unsupported transport protocol %v", s.transportProtocol)
	}
}

func (s *Session) inputClose(seg *segment) error {
	if seg.metadata.Protocol() == closeSessionRequest {
		ss := seg.metadata.(*sessionStruct)
		if s.transportProtocol == common.PacketTransport {
			if s.recvQueue.Remaining() > 0 {
				if err := s.moveRecvBufToRecvQueue(); err != nil {
					return fmt.Errorf("inputClose() failed: %w", err)
				}
			}
			nextRecv := s.nextRecv.Load()
			targetSeq := s.remoteCloseTargetSeq(ss.seq)
			if targetSeq <= nextRecv || ss.statusCode == uint8(statusQuotaExhausted) {
				if !s.remoteCloseRequested.Load() {
					s.remoteCloseSeq.Store(targetSeq)
					s.remoteCloseStatus.Store(uint32(ss.statusCode))
					s.remoteCloseRequested.Store(true)
				} else {
					if targetSeq > s.remoteCloseSeq.Load() {
						s.remoteCloseSeq.Store(targetSeq)
					}
					if ss.statusCode == uint8(statusQuotaExhausted) {
						s.remoteCloseStatus.Store(uint32(ss.statusCode))
					}
				}
				s.finishRemoteClose(false)
				return nil
			}
			// Earlier segments are still missing on the packet transport.
			// Request an ACK for our current nextRecv and wait briefly for
			// reordered or retransmitted segments before declaring truncation.
			if !s.remoteCloseRequested.Load() {
				s.remoteCloseSeq.Store(targetSeq)
				s.remoteCloseStatus.Store(uint32(ss.statusCode))
				s.remoteCloseDeadline.Store(s.clock.Now().UnixMicro() + s.remoteCloseGracePeriod().Microseconds())
				s.remoteCloseRequested.Store(true)
			} else if targetSeq > s.remoteCloseSeq.Load() {
				s.remoteCloseSeq.Store(targetSeq)
			}
			if ss.seq > nextRecv {
				s.requestPacketAck()
			}
			s.wakePacketOutput()
			return nil
		}

		if err := s.sendCloseSessionResponse(); err != nil {
			return err
		}
		if ss.statusCode == uint8(statusQuotaExhausted) {
			log.Infof("Remote requested to shut down the session because user has exhausted quota")
		} else {
			log.Debugf("Remote requested to shut down %v", s)
		}
		s.finalizeClose()
	} else if seg.metadata.Protocol() == closeSessionResponse {
		log.Debugf("Remote received the request from %v to shut down", s)
		if s.closeRequestSent.Load() || s.transportProtocol == common.StreamTransport {
			s.finalizeClose()
		}
	}
	return nil
}

// waitForRecvQueueSpace returns true when the recv queue has empty space.
// It returns false when the session is closed.
func (s *Session) waitForRecvQueueSpace() bool {
	for {
		select {
		case <-s.closedChan:
			return false
		default:
		}
		if s.recvQueue.Remaining() > 0 {
			return true
		}
		select {
		case <-s.closingChan:
			return false
		case <-s.closedChan:
			return false
		case <-time.After(backPressureDelay):
		}
	}
}

func (s *Session) moveRecvBufToRecvQueue() error {
	for {
		if s.recvQueue.Remaining() <= 0 {
			return nil
		}

		nextRecv := s.nextRecv.Load()
		seg, deleted := s.recvBuf.DeleteMinIf(func(iter *segment) bool {
			seq, _ := iter.Seq()
			return seq <= nextRecv
		})
		if seg == nil || !deleted {
			return nil
		}
		seq, _ := seg.Seq()
		if seq < nextRecv {
			continue // ignore this segment
		}
		if !s.recvQueue.Insert(seg) {
			// Can't move to recvQueue, try insert back to recvBuf.
			if !s.recvBuf.Insert(seg) {
				return fmt.Errorf("insert %v from receive queue back to receive buffer failed", seg)
			}
			return nil
		}
		s.nextRecv.Add(1)

		// Update remote window size.
		das, ok := seg.metadata.(*dataAckStruct)
		if ok {
			s.remoteWindowSize.Store(uint32(das.windowSize))
		}
	}
}

// ---------- OUTPUT ----------

func (s *Session) writeChunk(b []byte) (n int, err error) {
	if len(b) > maxPDU {
		return 0, io.ErrShortWrite
	}
	lowEntropyMode, lowEntropyRotation, sendLowEntropy := s.lowEntropySendConfig()

	// Stop writing when deadline is reached.
	var timeC <-chan time.Time
	if writeDeadline := s.writeDeadline.Load(); writeDeadline != 0 {
		timeC = time.After(time.Until(time.UnixMicro(writeDeadline)))
	}

	seqBeforeWrite, _ := s.sendQueue.MinSeq()

	// Determine number of fragments to write.
	nFragment := 1
	fragmentSize, err := maxFragmentSize(s.mtu, s.transportProtocol, lowEntropyMode)
	if err != nil {
		return 0, err
	}
	if len(b) > fragmentSize {
		nFragment = (len(b)-1)/fragmentSize + 1
	}
	for s.sendQueue.Remaining() <= nFragment { // reserve one slot for Close()
		select {
		case <-s.closingChan:
			return 0, io.ErrClosedPipe
		case <-s.closedChan:
			return 0, io.EOF
		case <-s.outputErr:
			return 0, io.ErrClosedPipe
		case <-timeC:
			return 0, stderror.ErrTimeout
		default:
		}
		time.Sleep(backPressureDelay) // add back pressure if queue is full
	}

	s.oLock.Lock()
	ptr := b
	for i := nFragment - 1; i >= 0; i-- {
		select {
		case <-s.closingChan:
			s.oLock.Unlock()
			return 0, io.ErrClosedPipe
		case <-s.closedChan:
			s.oLock.Unlock()
			return 0, io.EOF
		case <-s.outputErr:
			s.oLock.Unlock()
			return 0, io.ErrClosedPipe
		case <-timeC:
			s.oLock.Unlock()
			return 0, stderror.ErrTimeout
		default:
		}
		var protocol protocolType
		if s.isClient {
			protocol = dataClientToServer
			if sendLowEntropy {
				protocol = dataClientToServerLowEntropy
			}
		} else {
			protocol = dataServerToClient
			if sendLowEntropy {
				protocol = dataServerToClientLowEntropy
			}
		}
		partLen := mathext.Min(fragmentSize, len(ptr))
		part := ptr[:partLen]
		payloadLen := uint16(partLen)
		if sendLowEntropy {
			payloadLen, err = lowEntropyEncodedPayloadLen(partLen, lowEntropyMode)
			if err != nil {
				s.oLock.Unlock()
				return 0, err
			}
		}
		das := &dataAckStruct{
			baseStruct: baseStruct{
				protocol: uint8(protocol),
			},
			sessionID:  s.id,
			seq:        s.nextSend.Load(),
			unAckSeq:   s.nextRecv.Load(),
			windowSize: uint16(s.receiveWindowSize()),
			fragment:   uint8(i),
			payloadLen: payloadLen,
		}
		if sendLowEntropy {
			das.lowEntropyMode = uint8(lowEntropyMode)
			das.extractedPayloadLen = uint16(partLen)
			das.lowEntropyMaskRotation = uint8(lowEntropyRotation)
		}
		seg := &segment{
			metadata:  das,
			payload:   make([]byte, partLen),
			transport: s.transportProtocol,
		}
		copy(seg.payload, part)
		s.nextSend.Add(1)
		if !s.sendQueue.Insert(seg) {
			s.oLock.Unlock()
			return 0, fmt.Errorf("insert %v to send queue failed", seg)
		}
		ptr = ptr[partLen:]
	}
	s.oLock.Unlock()

	// To create back pressure, wait until sendQueue is empty or moving.
	shouldReturn := false
	for {
		select {
		case <-s.sendQueue.chanEmptyEvent:
			shouldReturn = true
		case <-s.closingChan:
			shouldReturn = true
		case <-s.closedChan:
			shouldReturn = true
		case <-s.outputErr:
			return 0, io.ErrClosedPipe
		case <-timeC:
			return 0, stderror.ErrTimeout
		// do not consume s.sendQueue.chanNotEmptyEvent,
		// because it is used to drive the output loop.
		default:
		}
		if shouldReturn {
			break
		}

		seqAfterWrite, err := s.sendQueue.MinSeq()
		if err != nil || seqAfterWrite > seqBeforeWrite {
			break
		} else {
			time.Sleep(backPressureDelay) // add back pressure if send queue is not moving
		}
	}

	return len(b), nil
}

func (s *Session) runOutputLoop(ctx context.Context) error {
	switch s.transportProtocol {
	case common.StreamTransport:
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-s.closedChan:
				return nil
			case <-s.sendQueue.chanNotEmptyEvent:
				s.runOutputOnceStream()
			}
		}
	case common.PacketTransport:
		// The packet output loop is driven by events and a timer.
		// The timer is armed for the earliest of the retransmission,
		// delayed ACK and heartbeat deadlines.
		timer := time.NewTimer(s.nextPacketOutputDelay())
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-s.closedChan:
				return nil
			case <-timer.C:
			case <-s.sendQueue.chanNotEmptyEvent:
			case <-s.packetOutputWakeup:
			}
			s.runOutputOncePacket()
			resetTimer(timer, s.nextPacketOutputDelay())
		}
	default:
		err := fmt.Errorf("unsupported transport protocol %v", s.transportProtocol)
		log.Debugf("%v %v", s, err)
		if s.outputHasErr.CompareAndSwap(false, true) {
			close(s.outputErr)
		}
		return s.closeWithError(err)
	}
}

func (s *Session) runOutputOnceStream() {
	if s.outputHasErr.Load() {
		// Can't run output.
		time.Sleep(minOutputInterval)
		return
	}

	s.oLock.Lock()
	var sentCloseRequest bool
	for {
		seg, ok := s.sendQueue.DeleteMin()
		if !ok {
			s.oLock.Unlock()
			break
		}
		if seg.Protocol() == closeSessionRequest {
			s.closeRequestSent.Store(true)
			sentCloseRequest = true
		}
		if err := s.output(seg, nil); err != nil {
			err = fmt.Errorf("output() failed: %w", err)
			log.Debugf("%v %v", s, err)
			if s.outputHasErr.CompareAndSwap(false, true) {
				close(s.outputErr)
			}
			s.oLock.Unlock() // s.oLock can be acquired by s.closeWithError().
			s.closeWithError(err)
			return
		}
	}
	if sentCloseRequest {
		s.finalizeClose()
	}
}

func (s *Session) runOutputOncePacket() {
	if s.outputHasErr.Load() {
		// Can't run output.
		time.Sleep(minOutputInterval)
		return
	}

	if s.remoteCloseRequested.Load() && s.recvQueue.Remaining() > 0 && s.clock.Now().UnixMicro() >= s.remoteCloseDeadline.Load() {
		s.finishRemoteClose(s.nextRecv.Load() < s.remoteCloseTargetSeq(s.remoteCloseSeq.Load()))
		return
	}

	var closeSessionReason error
	finalizeAfterCloseRetry := false
	hasLoss := false
	hasTimeout := false
	totalTransmissionCount := 0

	if s.sendBuf.Len() > 0 && s.clock.Now().UnixMicro() >= s.nextRetransmissionTime.Load() {
		// Resend segments in sendBuf.
		//
		// Iterate all the segments in sendBuf to update nextRetransmissionTime,
		// but only resend segments if needed.
		//
		// Retransmission is not limited by window.
		//
		// To avoid deadlock, session can't be closed inside Ascend().
		s.oLock.Lock()
		var nextTX int64 = math.MaxInt64
		s.sendBuf.Ascend(func(iter *segment) bool {
			now := s.clock.Now().UnixMicro()
			if iter.Protocol() == closeSessionRequest {
				if now-iter.txTime >= iter.txTimeout.Microseconds() {
					if iter.txCount >= closeRequestTxLimit {
						finalizeAfterCloseRetry = true
						return false
					}
					iter.ackCount = 0
					iter.txCount++
					iter.txTime = now
					iter.txTimeout = mathext.Min(s.rttStat.RTO()*time.Duration(math.Pow(txTimeoutBackOff, float64(iter.txCount))), maxBackOffDuration)
					if err := s.output(iter, s.RemoteAddr()); err != nil {
						err = fmt.Errorf("output() failed: %w", err)
						log.Debugf("%v %v", s, err)
						if s.outputHasErr.CompareAndSwap(false, true) {
							close(s.outputErr)
						}
						closeSessionReason = err
						return false
					}
					totalTransmissionCount++
				}
				nextTX = mathext.Min(nextTX, iter.txTime+iter.txTimeout.Microseconds())
				return true
			}

			if iter.txCount >= txCountLimit {
				err := fmt.Errorf("too many retransmission of %v", iter)
				log.Debugf("%v is unhealthy: %v", s, err)
				if s.outputHasErr.CompareAndSwap(false, true) {
					close(s.outputErr)
				}
				closeSessionReason = err
				return false
			}

			satisfyEarlyRetransmission := iter.ackCount >= earlyRetransmission && iter.txCount <= earlyRetransmissionLimit
			if satisfyEarlyRetransmission || now-iter.txTime >= iter.txTimeout.Microseconds() {
				if s.closeRequested.Load() && iter.txCount >= closeDataTxLimit && now-s.lastCloseProgressTime.Load() >= closeDrainStallTimeout.Microseconds() {
					closeSessionReason = stderror.ErrTimeout
					return false
				}
				if satisfyEarlyRetransmission {
					hasLoss = true
				} else {
					hasTimeout = true
				}
				iter.ackCount = 0
				iter.txCount++
				iter.txTime = now
				iter.txTimeout = mathext.Min(s.rttStat.RTO()*time.Duration(math.Pow(txTimeoutBackOff, float64(iter.txCount))), maxBackOffDuration)
				if isDataAckProtocol(iter.metadata.Protocol()) {
					das, _ := toDataAckStruct(iter.metadata)
					das.unAckSeq = s.nextRecv.Load()
				}
				if err := s.output(iter, s.RemoteAddr()); err != nil {
					err = fmt.Errorf("output() failed: %w", err)
					log.Debugf("%v %v", s, err)
					if s.outputHasErr.CompareAndSwap(false, true) {
						close(s.outputErr)
					}
					closeSessionReason = err
					return false
				}
				totalTransmissionCount++
			}
			// Use the deadline after a possible retransmission, so the
			// next check is not scheduled in the past.
			nextTX = mathext.Min(nextTX, iter.txTime+iter.txTimeout.Microseconds())
			return true
		})
		if nextTX != math.MaxInt64 {
			s.nextRetransmissionTime.Store(nextTX)
		}
		s.oLock.Unlock()
		if finalizeAfterCloseRetry {
			s.finalizeClose()
			return
		}
		if closeSessionReason != nil {
			s.closeWithError(closeSessionReason)
			return
		}
		if hasTimeout {
			s.cubicSendAlgorithm.OnTimeout()
		} else if hasLoss {
			s.cubicSendAlgorithm.OnLoss()
		}
	}

	// Send new segments in sendQueue.
	if s.canSendNextPacketSegment(totalTransmissionCount) {
		s.oLock.Lock()
		for {
			if s.sendBuf.Remaining() <= 1 {
				s.oLock.Unlock()
				break
			}
			if !s.canSendNextPacketSegment(totalTransmissionCount) {
				s.oLock.Unlock()
				break
			}

			seg, deleted := s.sendQueue.DeleteMinIf(func(iter *segment) bool {
				if iter.Protocol() == closeSessionRequest {
					return s.sendBuf.Len() == 0
				}
				return totalTransmissionCount < s.sendWindowSize()
			})
			if !deleted {
				s.oLock.Unlock()
				break
			}

			if seg.Protocol() == closeSessionRequest {
				s.closeRequestSent.Store(true)
			}
			seg.txCount++
			seg.txTime = s.clock.Now().UnixMicro()
			seg.txTimeout = mathext.Min(s.rttStat.RTO()*time.Duration(math.Pow(txTimeoutBackOff, float64(seg.txCount))), maxBackOffDuration)
			if isDataAckProtocol(seg.metadata.Protocol()) {
				das, _ := toDataAckStruct(seg.metadata)
				das.unAckSeq = s.nextRecv.Load()
			}
			// Make sure the segment is checked for retransmission no later
			// than its own deadline. When sendBuf is empty the stored
			// deadline is stale and the first check is scheduled early.
			deadline := seg.txTime + seg.txTimeout.Microseconds()
			if s.sendBuf.Len() == 0 {
				s.nextRetransmissionTime.Store(mathext.Min(deadline, seg.txTime+retransmissionCheckDelay.Microseconds()))
			} else if s.nextRetransmissionTime.Load() > deadline {
				s.nextRetransmissionTime.Store(deadline)
			}
			if !s.sendBuf.Insert(seg) {
				s.oLock.Unlock()
				err := fmt.Errorf("output() failed: insert %v to send buffer failed", seg)
				log.Debugf("%v %v", s, err)
				if s.outputHasErr.CompareAndSwap(false, true) {
					close(s.outputErr)
				}
				s.closeWithError(err)
				return
			}
			if err := s.output(seg, s.RemoteAddr()); err != nil {
				s.oLock.Unlock()
				err = fmt.Errorf("output() failed: %w", err)
				log.Debugf("%v %v", s, err)
				if s.outputHasErr.CompareAndSwap(false, true) {
					close(s.outputErr)
				}
				s.closeWithError(err)
				return
			} else {
				totalTransmissionCount++
			}
		}
	}

	if s.isPacketCloseDrainBlocked() && s.clock.Now().UnixMicro()-s.lastCloseProgressTime.Load() >= closeDrainStallTimeout.Microseconds() {
		s.closeWithError(stderror.ErrTimeout)
		return
	}

	// Send ACK or heartbeat if needed.
	// ACK is not limited by window.
	now := s.clock.Now().UnixMicro()
	ackDue := s.ackOnDataRecv.Load() && now >= s.ackDeadline.Load()
	jitteredInterval := sessionHeartbeatInterval + s.heartbeatJitter
	exceedHeartbeatInterval := now-s.lastTXTime.Load() > jitteredInterval.Microseconds()
	if !s.isClientPacketSessionOpening() && (ackDue || exceedHeartbeatInterval) {
		// Clear the request before reading nextRecv, so that a segment
		// received concurrently either is covered by this ACK or
		// requests a new one.
		s.ackOnDataRecv.Store(false)
		baseStruct := baseStruct{}
		if s.isClient {
			baseStruct.protocol = uint8(ackClientToServer)
		} else {
			baseStruct.protocol = uint8(ackServerToClient)
		}
		s.oLock.Lock()
		ackSeg := &segment{
			metadata: &dataAckStruct{
				baseStruct: baseStruct,
				sessionID:  s.id,
				seq:        uint32(mathext.Max(0, int(s.nextSend.Load())-1)),
				unAckSeq:   s.nextRecv.Load(),
				windowSize: uint16(s.receiveWindowSize()),
			},
			transport: s.transportProtocol}
		err := s.output(ackSeg, s.RemoteAddr())
		s.oLock.Unlock()
		if err != nil {
			err = fmt.Errorf("output() failed: %w", err)
			log.Debugf("%v %v", s, err)
			if s.outputHasErr.CompareAndSwap(false, true) {
				close(s.outputErr)
			}
			s.closeWithError(err)
		}
		s.heartbeatJitter = randomHeartbeatJitter()
	}
}

// canSendNextPacketSegment reports whether the first queued segment is
// eligible to be sent now, without mutating sendQueue notification channels.
func (s *Session) canSendNextPacketSegment(totalTransmissionCount int) bool {
	canSend := false
	s.sendQueue.Ascend(func(iter *segment) bool {
		if iter.Protocol() == closeSessionRequest {
			canSend = s.sendBuf.Len() == 0
			return false
		}
		if s.isClientPacketSessionOpening() && isDataProtocol(iter.Protocol()) {
			canSend = false
			return false
		}
		canSend = totalTransmissionCount < s.sendWindowSize()
		return false
	})
	return canSend
}

// nextPacketOutputDelay returns how long the packet output loop can sleep
// before it must run again.
func (s *Session) nextPacketOutputDelay() time.Duration {
	now := s.clock.Now().UnixMicro()
	var next int64 = math.MaxInt64
	if s.sendBuf.Len() > 0 {
		next = mathext.Min(next, s.nextRetransmissionTime.Load())
	} else if s.isPacketCloseDrainBlocked() {
		next = mathext.Min(next, s.lastCloseProgressTime.Load()+closeDrainStallTimeout.Microseconds())
	}
	if s.remoteCloseRequested.Load() && s.recvQueue.Remaining() > 0 {
		next = mathext.Min(next, s.remoteCloseDeadline.Load())
	}
	if !s.isClientPacketSessionOpening() {
		if s.ackOnDataRecv.Load() {
			next = mathext.Min(next, s.ackDeadline.Load())
		}
		jitteredInterval := sessionHeartbeatInterval + s.heartbeatJitter
		next = mathext.Min(next, s.lastTXTime.Load()+jitteredInterval.Microseconds())
	}
	if next == math.MaxInt64 {
		// Nothing is scheduled. Keep the session alive.
		return sessionHeartbeatInterval
	}

	delay := time.Duration(next-now) * time.Microsecond
	if delay <= 0 {
		return minOutputInterval
	}
	return delay
}

// wakePacketOutput wakes up the packet output loop without blocking.
func (s *Session) wakePacketOutput() {
	select {
	case s.packetOutputWakeup <- struct{}{}:
	default:
	}
}

// requestPacketAck asks the packet output loop to acknowledge received data.
// The ACK is delayed by up to packetAckDelay to combine multiple requests.
func (s *Session) requestPacketAck() {
	if s.ackOnDataRecv.Load() {
		// An ACK is already pending.
		return
	}
	s.ackDeadline.Store(s.clock.Now().UnixMicro() + packetAckDelay.Microseconds())
	s.ackOnDataRecv.Store(true)
	s.wakePacketOutput()
}

func (s *Session) output(seg *segment, remoteAddr net.Addr) error {
	switch s.transportProtocol {
	case common.StreamTransport:
		if err := s.conn.(*StreamUnderlay).writeOneSegment(seg); err != nil {
			return fmt.Errorf("TCPUnderlay.writeOneSegment() failed: %v", err)
		}
	case common.PacketTransport:
		err := s.conn.(*PacketUnderlay).writeOneSegment(seg, remoteAddr)
		if err != nil {
			if !stderror.IsNotReady(err) {
				return fmt.Errorf("UDPUnderlay.writeOneSegment() failed: %v", err)
			}
			if log.IsLevelEnabled(log.TraceLevel) {
				log.Tracef("UDPUnderlay.writeOneSegment() failed: %v. Will retry later.", err)
			}
			return nil
		}
	default:
		return fmt.Errorf("unsupported transport protocol %v", s.transportProtocol)
	}
	seq, _ := seg.Seq()
	s.lastSend.Store(seq)
	s.lastTXTime.Store(s.clock.Now().UnixMicro())
	return nil
}

// ---------- CLOSE ----------

func (s *Session) closeWithError(err error) error {
	if err == nil {
		if !s.closeInitiated.CompareAndSwap(false, true) {
			return nil
		}
		s.lastCloseProgressTime.Store(s.clock.Now().UnixMicro())
		s.markClosing()
		log.Debugf("Closing %v", s)

		if !s.canSendCloseRequest() {
			s.finalizeClose()
			return nil
		}
		select {
		case <-s.ready:
		default:
			// Event loops were never started; finalize synchronously.
			s.finalizeClose()
			return nil
		}

		s.oLock.Lock()
		if s.isState(sessionClosed) {
			s.oLock.Unlock()
			return nil
		}
		seg := s.newCloseSessionRequestSegment()
		inserted := s.sendQueue.Insert(seg)
		s.oLock.Unlock()

		if !inserted {
			s.oLock.Lock()
			if !s.isState(sessionClosed) && !s.closeRequestSent.Swap(true) {
				if outErr := s.output(seg, s.RemoteAddr()); outErr != nil {
					log.Debugf("output() failed: %v", outErr)
				}
			}
			s.oLock.Unlock()
			s.finalizeClose()
			return nil
		}

		if s.transportProtocol == common.PacketTransport {
			s.wakePacketOutput()
		}
		return nil
	}

	// Abortive close: immediately terminate even if graceful close is draining.
	s.markClosing()
	if s.abortRequested.CompareAndSwap(false, true) {
		log.Debugf("Closing %v with error %v", s, err)
		shouldSendAbortClose := s.transportProtocol == common.PacketTransport || !errors.Is(err, io.ErrClosedPipe)
		if shouldSendAbortClose && !s.outputHasErr.Load() && s.canSendCloseRequest() && !s.closeRequestSent.Swap(true) {
			s.oLock.Lock()
			if !s.isState(sessionClosed) {
				seg := s.newCloseSessionRequestSegment()
				if outErr := s.output(seg, s.RemoteAddr()); outErr != nil {
					log.Debugf("output() failed: %v", outErr)
				}
			}
			s.oLock.Unlock()
		}
	}
	s.finalizeClose()
	return nil
}

func (s *Session) markClosing() {
	s.closeInitiated.Store(true)
	s.lastCloseProgressTime.CompareAndSwap(0, s.clock.Now().UnixMicro())
	s.closeRequested.Store(true)
	s.closingOnce.Do(func() {
		close(s.closingChan)
	})
}

func (s *Session) canSendCloseRequest() bool {
	if s.conn == nil {
		return false
	}
	if s.transportProtocol != common.StreamTransport && s.transportProtocol != common.PacketTransport {
		return false
	}
	if !s.isState(sessionAttached) && !s.isState(sessionEstablished) {
		return false
	}
	if s.isClient && !s.openSessionRequestSent.Load() {
		return false
	}
	return true
}

// newCloseSessionRequestSegment constructs a closeSessionRequest segment.
// Caller must hold s.oLock.
func (s *Session) newCloseSessionRequestSegment() *segment {
	var seq uint32
	if !s.hasCloseRequestSeq.Swap(true) {
		seq = s.nextSend.Load()
		s.nextSend.Add(1)
		s.closeRequestSeq.Store(seq)
	} else {
		seq = s.closeRequestSeq.Load()
	}
	seg := &segment{
		metadata: &sessionStruct{
			baseStruct: baseStruct{
				protocol: uint8(closeSessionRequest),
			},
			sessionID:  s.id,
			seq:        seq,
			statusCode: uint8(s.status),
		},
		transport: s.transportProtocol,
	}
	if p := s.block.Load(); p != nil {
		seg.block = *p
	}
	return seg
}

// isPacketCloseDrainBlocked reports whether a closing packet session has
// queued segments before closeSessionRequest that cannot enter sendBuf.
func (s *Session) isPacketCloseDrainBlocked() bool {
	return s.closeRequested.Load() &&
		!s.closeRequestSent.Load() &&
		s.sendBuf.Len() == 0 &&
		s.sendQueue.Len() > 0 &&
		!s.canSendNextPacketSegment(0)
}

func (s *Session) finalizeClose() {
	s.markClosing()
	s.finalizeOnce.Do(func() {
		s.oLock.Lock()
		// Don't clear receive buf and queue, because read is allowed after
		// the session is closed.
		s.sendQueue.DeleteAll()
		s.sendBuf.DeleteAll()
		s.oLock.Unlock()

		s.forwardStateTo(sessionClosed)
		close(s.closedChan)
		log.Debugf("Closed %v", s)
		if s.conn != nil {
			metrics.CurrEstablished.Add(-1)
		}
	})
}

// remoteCloseTargetSeq returns the sequence number that nextRecv must reach
// for a remote packet close to be complete without missing segments.
func (s *Session) remoteCloseTargetSeq(candidateSeq uint32) uint32 {
	targetSeq := candidateSeq
	if s.remoteCloseRequested.Load() {
		targetSeq = mathext.Max(targetSeq, s.remoteCloseSeq.Load())
	}
	if maxBufSeq, err := s.recvBuf.MaxSeq(); err == nil && maxBufSeq < math.MaxUint32 {
		targetSeq = mathext.Max(targetSeq, maxBufSeq+1)
	}
	return targetSeq
}

func (s *Session) remoteCloseGracePeriod() time.Duration {
	if s.rttStat.SmoothedRTT() == 0 {
		return defaultRemoteCloseGracePeriod
	}
	return mathext.Max(minRemoteCloseGracePeriod, mathext.Min(maxRemoteCloseGracePeriod, 2*s.rttStat.RTO()))
}

func (s *Session) finishRemoteClose(truncated bool) {
	if !s.remoteCloseDone.CompareAndSwap(false, true) {
		return
	}
	if truncated {
		if s.inputHasErr.CompareAndSwap(false, true) {
			close(s.inputErr)
		}
	}
	if err := s.sendCloseSessionResponse(); err != nil {
		log.Debugf("%v sendCloseSessionResponse() failed: %v", s, err)
	}
	if statusCode(s.remoteCloseStatus.Load()) == statusQuotaExhausted {
		log.Infof("Remote requested to shut down the session because user has exhausted quota")
	} else {
		log.Debugf("Remote requested to shut down %v", s)
	}
	s.finalizeClose()
}

func (s *Session) sendCloseSessionResponse() error {
	s.oLock.Lock()
	seg2 := &segment{
		metadata: &sessionStruct{
			baseStruct: baseStruct{
				protocol: uint8(closeSessionResponse),
			},
			sessionID:  s.id,
			seq:        s.nextSend.Load(),
			statusCode: uint8(statusOK),
			payloadLen: 0,
		},
		transport: s.transportProtocol,
	}
	if p := s.block.Load(); p != nil {
		seg2.block = *p
	}
	s.nextSend.Add(1)
	// The response will not retry unless a duplicate closeSessionRequest arrives.
	err := s.output(seg2, s.RemoteAddr())
	s.oLock.Unlock()
	if err != nil {
		return fmt.Errorf("output() failed: %v", err)
	}
	return nil
}

// ---------- OTHERS ----------

// sendWindowSize determines how many more packets this session can send.
func (s *Session) sendWindowSize() int {
	return mathext.Max(0, mathext.Min(int(s.cubicSendAlgorithm.CongestionWindowSize())-s.sendBuf.Len(), int(s.remoteWindowSize.Load())))
}

// receiveWindowSize determines how many more packets this session can receive.
func (s *Session) receiveWindowSize() int {
	return mathext.Max(0, segmentTreeCapacity-s.recvBuf.Len()-s.recvQueue.Len())
}

// lowEntropySendConfig snapshots the effective send decision for this
// session.
func (s *Session) lowEntropySendConfig() (appctlpb.LowEntropyMode, appctlpb.LowEntropyMaskRotation, bool) {
	mode, rotation, enabled := extractLowEntropyConfig(s.trafficPattern)
	if !enabled {
		return appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_OFF, appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_NO_ROTATION, false
	}
	if !s.isClient && !s.clientUseLowEntropy.Load() {
		return appctlpb.LowEntropyMode_LOW_ENTROPY_MODE_OFF, appctlpb.LowEntropyMaskRotation_LOW_ENTROPY_MASK_NO_ROTATION, false
	}
	return mode, rotation, true
}

func (s *Session) checkQuota(userName string) (ok bool, err error) {
	policy := s.userPolicy.Load()
	if policy == nil {
		return true, fmt.Errorf("no registered user")
	}
	if policy.Name() != userName {
		return true, fmt.Errorf("user %s is not found", userName)
	}
	if len(policy.Quotas()) == 0 {
		return true, nil
	}

	metricGroupName := fmt.Sprintf(metrics.UserMetricGroupFormat, userName)
	metricGroup := metrics.GetMetricGroupByName(metricGroupName)
	if metricGroup == nil {
		return true, fmt.Errorf("metric group %s is not found", metricGroupName)
	}
	uploadBytes, found := metricGroup.GetMetric(metrics.UserMetricUploadBytes)
	if !found {
		return true, fmt.Errorf("metric %s in group %s is not found", metrics.UserMetricUploadBytes, metricGroupName)
	}
	downloadBytes, found := metricGroup.GetMetric(metrics.UserMetricDownloadBytes)
	if !found {
		return true, fmt.Errorf("metric %s in group %s is not found", metrics.UserMetricDownloadBytes, metricGroupName)
	}
	for _, quota := range policy.Quotas() {
		now := time.Now()
		then := now.Add(-time.Duration(quota.Days()) * 24 * time.Hour)
		totalBytes := uploadBytes.(*metrics.Counter).DeltaBetween(then, now)
		totalBytes += downloadBytes.(*metrics.Counter).DeltaBetween(then, now)
		if totalBytes/1048576 > int64(quota.Megabytes()) {
			return false, nil
		}
	}
	return true, nil
}

// resetTimer stops, drains and re-arms the timer. The caller must be the
// only receiver of the timer channel.
func resetTimer(timer *time.Timer, d time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(d)
}

// randomHeartbeatJitter returns a duration in [-1s, +1s] at millisecond granularity.
func randomHeartbeatJitter() time.Duration {
	jitterMs := mrand.Intn(2*sessionHeartbeatJitterMs+1) - sessionHeartbeatJitterMs
	return time.Duration(jitterMs) * time.Millisecond
}

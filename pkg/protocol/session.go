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

	// Number of ack to trigger early retransmission.
	earlyRetransmission = 3
	// Maximum number of early retransmission attempt.
	earlyRetransmissionLimit = 1
	// Send timeout back off multiplier.
	txTimeoutBackOff = 1.5
	// Maximum back off duration.
	maxBackOffDuration = 5 * time.Second

	// Maximum transmissions of closeSessionRequest after all prior segments are acknowledged.
	closeRequestTxLimit = 3
	// Minimum transmissions of an unacknowledged segment before a closing session times out on stall.
	closeDataTxLimit = 3
	// Maximum time without cumulative ACK progress after Close() before aborting drain.
	closeDrainStallTimeout = 3 * time.Second

	// Bounds on how long a packet receiver waits for missing segments before a received closeSessionRequest.
	minRemoteCloseGracePeriod     = 100 * time.Millisecond
	defaultRemoteCloseGracePeriod = 500 * time.Millisecond
	maxRemoteCloseGracePeriod     = 1 * time.Second
)

// sessionState can only move to a bigger number.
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

// remoteCloseState tracks peer-initiated close progress on packet transport.
// remoteCloseState can only move to a bigger number.
type remoteCloseState int32

const (
	remoteCloseNone    remoteCloseState = 0
	remoteClosePending remoteCloseState = 1 // waiting for missing segments
	remoteCloseDone    remoteCloseState = 2
)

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

	ready chan struct{} // indicate the session is ready to use

	readDeadline        atomic.Int64  // read deadline, in microseconds since Unix epoch
	writeDeadline       atomic.Int64  // write deadline, in microseconds since Unix epoch
	readDeadlineUpdate  chan struct{} // notify blocked Read() when read deadline changes
	writeDeadlineUpdate chan struct{} // notify blocked Write() when write deadline changes
	inputHasErr         atomic.Bool   // input has error
	inputErr            chan error    // this channel is closed when input has error
	outputHasErr        atomic.Bool   // output has error
	outputErr           chan error    // this channel is closed when output has error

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

	// ---- close lifecycle and data drain ----
	closingOnce           sync.Once     // guard initiating local/terminal close once
	closingChan           chan struct{} // closed when close starts; unblocks Read/Write while outbound data drains
	abortRequested        atomic.Bool   // guard sending best-effort abort close once
	finalizeOnce          sync.Once     // guard terminal session teardown once
	closedChan            chan struct{} // closed when session teardown is complete
	hasCloseRequestSeq    bool          // guarded by oLock: whether closeRequestSeq has been assigned
	closeRequestSeq       uint32        // guarded by oLock: sequence number reserved for closeSessionRequest
	closeRequestSent      atomic.Bool   // whether closeSessionRequest has been sent on the wire
	lastCloseProgressTime atomic.Int64  // last outbound drain progress while closing, in microseconds since Unix epoch
	remoteCloseState      atomic.Int32  // packet remote close state (remoteCloseState)
	remoteCloseSeq        atomic.Uint32 // target nextRecv sequence number for clean packet remote close
	remoteCloseStatus     atomic.Uint32 // status code carried by peer closeSessionRequest
	remoteCloseDeadline   atomic.Int64  // deadline to receive missing segments before remoteCloseSeq, in microseconds since Unix epoch

	rttStat            *congestion.RTTStats
	cubicSendAlgorithm *congestion.CubicSendAlgorithm
	remoteWindowSize   atomic.Uint32
	feedback           recvFeedback
	recovery           serverRecovery // guarded by oLock; only used by the UDP server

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
		readDeadlineUpdate:        make(chan struct{}, 1),
		writeDeadlineUpdate:       make(chan struct{}, 1),
		inputErr:                  make(chan error),
		outputErr:                 make(chan error),
		sendQueue:                 newSegmentTree(segmentSendQueueTreeCapacity),
		sendBuf:                   newSegmentTree(segmentTreeCapacity),
		recvBuf:                   newSegmentTree(segmentTreeCapacity),
		recvQueue:                 newSegmentTree(segmentTreeCapacity),
		recvChan:                  make(chan *segment, segmentChanCapacity),
		packetOutputWakeup:        make(chan struct{}, 1),
		closingChan:               make(chan struct{}),
		closedChan:                make(chan struct{}),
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
	if len(b) == 0 {
		return 0, nil
	}

	s.rLock.Lock()
	defer s.rLock.Unlock()

	if log.IsLevelEnabled(log.TraceLevel) {
		log.Tracef("%v trying to read %d bytes", s, len(b))
	}

	var dlTimer deadlineTimer
	defer dlTimer.stop()
	if isDeadlineExpired(s.readDeadline.Load()) {
		return 0, stderror.ErrTimeout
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

			timeC, expired := dlTimer.update(s.readDeadline.Load())
			if expired {
				return 0, stderror.ErrTimeout
			}

			// recvQueue is empty and we haven't read anything.
			// Wait for incoming segments, close, error, or read deadline.
			select {
			case <-s.recvQueue.chanNotEmptyEvent:
				continue
			case <-s.inputErr:
			case <-s.closingChan:
			case <-s.readDeadlineUpdate:
				continue
			case <-timeC:
				return 0, stderror.ErrTimeout
			}

			// Drain any segments queued before the error or close signal.
			if s.recvQueue.Len() > 0 {
				continue
			}

			if s.inputHasErr.Load() {
				return 0, io.ErrUnexpectedEOF
			}
			return 0, io.EOF
		}
	}

	if log.IsLevelEnabled(log.TraceLevel) {
		log.Tracef("%v read %d bytes", s, n)
	}

	if !s.isClient && s.transportProtocol == common.PacketTransport {
		s.afterPacketRead()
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

	if s.isClosing() || s.isStateAfter(sessionClosed, true) {
		return 0, io.ErrClosedPipe
	}
	if s.isStateBefore(sessionAttached, false) {
		return 0, fmt.Errorf("%v is not ready for Write()", s)
	}
	if isDeadlineExpired(s.writeDeadline.Load()) {
		return 0, stderror.ErrTimeout
	}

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

// Close initiates a graceful session shutdown.
func (s *Session) Close() error {
	return s.gracefulClose()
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
	if err := s.SetReadDeadline(t); err != nil {
		return err
	}
	return s.SetWriteDeadline(t)
}

// SetReadDeadline implements net.Conn.
func (s *Session) SetReadDeadline(t time.Time) error {
	s.readDeadline.Store(deadlineToMicros(t))
	select {
	case s.readDeadlineUpdate <- struct{}{}:
	default:
	}
	return nil
}

// SetWriteDeadline implements net.Conn.
func (s *Session) SetWriteDeadline(t time.Time) error {
	s.writeDeadline.Store(deadlineToMicros(t))
	select {
	case s.writeDeadlineUpdate <- struct{}{}:
	default:
	}
	return nil
}

// OnHandshakeTimeout notifies the session that an application-level handshake
// timed out. If this client stream session has sent an open session request
// without receiving any response from the server, scheduling new sessions on
// the underlying StreamUnderlay is disabled immediately.
func (s *Session) OnHandshakeTimeout() {
	if !s.isClient || s.conn == nil || s.transportProtocol != common.StreamTransport {
		return
	}
	if !s.openSessionRequestSent.Load() || !s.isClientOpening() {
		return
	}
	if streamUnderlay, ok := s.conn.(*StreamUnderlay); ok {
		log.Debugf("Disabling %v after session %d handshake timeout", streamUnderlay, s.id)
		streamUnderlay.Scheduler().SetRemainingTime(0)
	}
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

func (s *Session) isClientOpening() bool {
	return s.isClient && s.isState(sessionAttached)
}

func (s *Session) isClientPacketSessionOpening() bool {
	return s.isClientOpening() && s.transportProtocol == common.PacketTransport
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
				s.markInputErr()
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

		// Register server per user metrics. This can be late since the application may already
		// read and write the session in another goroutine.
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
		// Client considers the session established when:
		// 1. the server sends an explicit openSessionResponse, or
		// 2. the server sends a data segment, which implies the session is established on the server side.
		if s.isClientOpening() && (protocol == openSessionResponse || isDataProtocol(protocol)) {
			if s.transportProtocol == common.PacketTransport {
				s.noteCloseProgress()
			}
			s.forwardStateTo(sessionEstablished)
			if s.transportProtocol == common.PacketTransport {
				s.wakePacketOutput()
			}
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
		if das, ok := seg.metadata.(*dataAckStruct); ok {
			s.ackSendBuf(das)
		}
		if s.sendQueue.Len() > 0 {
			s.wakePacketOutput()
		}

		// Keep one slot for the missing head: a full reorder buffer cannot
		// advance if it rejects the very packet that closes the gap.
		seq, _ := seg.Seq()
		prevNextRecv := s.nextRecv.Load()
		if s.isClient {
			s.requestPacketAck()
		}
		space := s.receiveWindowSize()
		if space <= 0 || (!s.isClient && (seq < prevNextRecv || (space == 1 && seq > prevNextRecv))) {
			if !s.isClient {
				if seq >= prevNextRecv {
					windowDrops.Add(1)
				}
				s.afterPacketReceive(seq, prevNextRecv, false)
			}
			return nil
		}
		if !s.recvBuf.Insert(seg) {
			if !s.isClient {
				windowDrops.Add(1)
				s.afterPacketReceive(seq, prevNextRecv, false)
			}
			if log.IsLevelEnabled(log.TraceLevel) {
				log.Tracef("%v dropped %v because insert to receive buffer failed", s, seg)
			}
			return nil
		}

		// Move segments from recvBuf to recvQueue.
		if s.waitForRecvQueueSpace() {
			if err := s.moveRecvBufToRecvQueue(); err != nil {
				return fmt.Errorf("inputData() failed: %w", err)
			}
		}

		// Make sure the segments moved to recvQueue are acknowledged,
		// even if an ACK was sent while they were being processed.
		if s.isClient {
			s.requestPacketAck()
		} else {
			s.afterPacketReceive(seq, prevNextRecv, true)
		}
		if s.advanceRemoteCloseOnData(seg, prevNextRecv) {
			return nil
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
				if s.transportProtocol == common.PacketTransport {
					s.wakePacketOutput()
				}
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
		das := seg.metadata.(*dataAckStruct)
		s.ackSendBuf(das)
		if !s.isClient {
			return nil
		}
		unAckSeq := das.unAckSeq

		// Update acknowledge count for early retransmission.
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
	switch seg.metadata.Protocol() {
	case closeSessionRequest:
		ss := seg.metadata.(*sessionStruct)
		if s.transportProtocol == common.PacketTransport {
			return s.onPacketCloseRequest(ss)
		}
		if err := s.sendCloseSessionResponse(); err != nil {
			return err
		}
		s.logRemoteClose(statusCode(ss.statusCode))
		s.finalizeClose()
	case closeSessionResponse:
		if log.IsLevelEnabled(log.TraceLevel) {
			log.Tracef("Remote received the request from %v to shut down", s)
		}
		if s.closeRequestSent.Load() || s.transportProtocol == common.StreamTransport {
			s.finalizeClose()
		}
	}
	return nil
}

// ackSendBuf removes cumulatively acknowledged data segments from sendBuf,
// updates RTT/congestion/window state, and records outbound close progress.
func (s *Session) ackSendBuf(das *dataAckStruct) {
	if !s.isClient {
		s.serverAck(das)
		return
	}
	unAckSeq := das.unAckSeq
	ackProgress := false
	for {
		ackedSeg, deleted := s.sendBuf.DeleteMinIf(func(iter *segment) bool {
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
		if ackedSeg.txCount == 1 {
			s.rttStat.UpdateRTT(time.Duration(s.clock.Now().UnixMicro()-ackedSeg.txTime) * time.Microsecond)
		}
		s.cubicSendAlgorithm.OnAck()
	}
	prevWindow := s.remoteWindowSize.Swap(uint32(das.windowSize))
	if ackProgress || (prevWindow == 0 && das.windowSize > 0) {
		s.noteCloseProgress()
	}
}

// waitForRecvQueueSpace returns true when the recv queue has empty space.
// It returns false when the session is closed, or when the queue is full and
// local Read() has stopped draining because closing began.
func (s *Session) waitForRecvQueueSpace() bool {
	for {
		if s.isClosed() {
			return false
		}
		if s.recvQueue.Remaining() > 0 {
			return true
		}
		select {
		case <-s.closingChan:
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
		if ok && s.isClient {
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
	var dlTimer deadlineTimer
	defer dlTimer.stop()
	var bpTimer *time.Timer
	defer func() {
		if bpTimer != nil {
			bpTimer.Stop()
		}
	}()
	armBackPressureTimer := func() <-chan time.Time {
		if bpTimer == nil {
			bpTimer = time.NewTimer(backPressureDelay)
		} else {
			resetTimer(bpTimer, backPressureDelay)
		}
		return bpTimer.C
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
		timeC, expired := dlTimer.update(s.writeDeadline.Load())
		if expired {
			return 0, stderror.ErrTimeout
		}
		select {
		case <-s.closingChan:
			return 0, io.ErrClosedPipe
		case <-s.outputErr:
			return 0, io.ErrClosedPipe
		case <-s.writeDeadlineUpdate:
		case <-timeC:
			return 0, stderror.ErrTimeout
		case <-armBackPressureTimer(): // add back pressure if queue is full
		}
	}

	s.oLock.Lock()
	ptr := b
	for i := nFragment - 1; i >= 0; i-- {
		if isDeadlineExpired(s.writeDeadline.Load()) {
			s.oLock.Unlock()
			return 0, stderror.ErrTimeout
		}
		select {
		case <-s.closingChan:
			s.oLock.Unlock()
			return 0, io.ErrClosedPipe
		case <-s.outputErr:
			s.oLock.Unlock()
			return 0, io.ErrClosedPipe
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
	for {
		select {
		case <-s.sendQueue.chanEmptyEvent:
			return len(b), nil
		case <-s.closingChan:
			return len(b), nil
		case <-s.outputErr:
			return 0, io.ErrClosedPipe
		// do not consume s.sendQueue.chanNotEmptyEvent,
		// because it is used to drive the output loop.
		default:
		}

		seqAfterWrite, err := s.sendQueue.MinSeq()
		if err != nil || seqAfterWrite > seqBeforeWrite {
			break
		}

		timeC, expired := dlTimer.update(s.writeDeadline.Load())
		if expired {
			return 0, stderror.ErrTimeout
		}
		select {
		case <-s.sendQueue.chanEmptyEvent:
			return len(b), nil
		case <-s.closingChan:
			return len(b), nil
		case <-s.outputErr:
			return 0, io.ErrClosedPipe
		case <-s.writeDeadlineUpdate:
		case <-timeC:
			return 0, stderror.ErrTimeout
		case <-armBackPressureTimer(): // add back pressure if send queue is not moving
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
		s.failOutput(err)
		return nil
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
			s.oLock.Unlock() // s.oLock can be acquired by s.failOutput().
			s.failOutput(fmt.Errorf("output() failed: %w", err))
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

	if s.remoteCloseGraceExpired() {
		s.finishRemoteClose(statusCode(s.remoteCloseStatus.Load()), s.nextRecv.Load() < s.remoteCloseTargetSeq(s.remoteCloseSeq.Load()))
		return
	}

	if !s.isClient {
		// Accept can return before the input loop has installed the session
		// context. Never charge an unsent first write against the flight.
		if s.isState(sessionAttached) && !s.isClosing() {
			return
		}
		s.maybeSendPacketAckOrHeartbeat()
		if !s.sendServerPackets() {
			return
		}
	} else {
		txCount, stopped := s.retransmitPacketSendBuf()
		if stopped || !s.flushPacketSendQueue(txCount) {
			return
		}
	}

	if s.isPacketCloseDrainBlocked() && s.isCloseDrainStalled(s.clock.Now().UnixMicro()) {
		s.closeWithError(stderror.ErrTimeout)
		return
	}

	if s.isClient {
		s.maybeSendPacketAckOrHeartbeat()
	}
}

// retransmitPacketSendBuf is the stock client retransmission loop.
// Retransmissions are not limited by congestion or receive windows.
func (s *Session) retransmitPacketSendBuf() (txCount int, stopped bool) {
	if s.sendBuf.Len() == 0 || s.clock.Now().UnixMicro() < s.nextRetransmissionTime.Load() {
		return 0, false
	}

	var (
		abortErr                error
		outputFailed            bool
		finalizeAfterCloseRetry bool
		hasLoss                 bool
		hasTimeout              bool
		nextTX                  int64 = math.MaxInt64
	)

	// Session cannot be closed inside Ascend() because sendBuf.mu and oLock are held.
	s.oLock.Lock()
	s.sendBuf.Ascend(func(iter *segment) bool {
		now := s.clock.Now().UnixMicro()
		if iter.Protocol() == closeSessionRequest {
			if now-iter.txTime >= iter.txTimeout.Microseconds() {
				if iter.txCount >= closeRequestTxLimit {
					finalizeAfterCloseRetry = true
					return false
				}
				s.preparePacketSegmentTx(iter, now)
				if err := s.output(iter, s.RemoteAddr()); err != nil {
					abortErr = fmt.Errorf("output() failed: %w", err)
					outputFailed = true
					return false
				}
				txCount++
			}
			nextTX = mathext.Min(nextTX, iter.txTime+iter.txTimeout.Microseconds())
			return true
		}

		if iter.txCount >= txCountLimit {
			abortErr = fmt.Errorf("too many retransmission of %v", iter)
			outputFailed = true
			return false
		}

		earlyRetransmit := iter.ackCount >= earlyRetransmission && iter.txCount <= earlyRetransmissionLimit
		if earlyRetransmit || now-iter.txTime >= iter.txTimeout.Microseconds() {
			if iter.txCount >= closeDataTxLimit && s.isCloseDrainStalled(now) {
				abortErr = stderror.ErrTimeout
				return false
			}
			if earlyRetransmit {
				hasLoss = true
			} else {
				hasTimeout = true
			}
			s.preparePacketSegmentTx(iter, now)
			if err := s.output(iter, s.RemoteAddr()); err != nil {
				abortErr = fmt.Errorf("output() failed: %w", err)
				outputFailed = true
				return false
			}
			txCount++
		}
		// Schedule the next check after any updated deadline so it is not in the past.
		nextTX = mathext.Min(nextTX, iter.txTime+iter.txTimeout.Microseconds())
		return true
	})
	if nextTX != math.MaxInt64 {
		s.nextRetransmissionTime.Store(nextTX)
	}
	s.oLock.Unlock()

	if finalizeAfterCloseRetry {
		s.finalizeClose()
		return txCount, true
	}
	if abortErr != nil {
		if outputFailed {
			s.failOutput(abortErr)
		} else {
			s.closeWithError(abortErr)
		}
		return txCount, true
	}
	if hasTimeout {
		s.cubicSendAlgorithm.OnTimeout()
	} else if hasLoss {
		s.cubicSendAlgorithm.OnLoss()
	}
	return txCount, false
}

// flushPacketSendQueue moves eligible segments from sendQueue to sendBuf and transmits them.
// It returns false if an output error closed the session.
func (s *Session) flushPacketSendQueue(txCount int) bool {
	if !s.canSendNextPacketSegment(txCount) {
		return true
	}

	s.oLock.Lock()
	for {
		if s.sendBuf.Remaining() <= 1 || !s.canSendNextPacketSegment(txCount) {
			s.oLock.Unlock()
			return true
		}

		seg, deleted := s.sendQueue.DeleteMinIf(func(iter *segment) bool {
			return s.canSendPacketSegment(iter, txCount)
		})
		if !deleted {
			s.oLock.Unlock()
			return true
		}

		if seg.Protocol() == closeSessionRequest {
			s.closeRequestSent.Store(true)
		}
		s.preparePacketSegmentTx(seg, s.clock.Now().UnixMicro())

		// Make sure the segment is checked for retransmission no later than its
		// own deadline. When sendBuf is empty, overwrite any stale timestamp.
		deadline := seg.txTime + seg.txTimeout.Microseconds()
		if s.sendBuf.Len() == 0 || s.nextRetransmissionTime.Load() > deadline {
			s.nextRetransmissionTime.Store(deadline)
		}

		if !s.sendBuf.Insert(seg) {
			s.oLock.Unlock()
			s.failOutput(fmt.Errorf("output() failed: insert %v to send buffer failed", seg))
			return false
		}
		if err := s.output(seg, s.RemoteAddr()); err != nil {
			s.oLock.Unlock()
			s.failOutput(fmt.Errorf("output() failed: %w", err))
			return false
		}
		txCount++
	}
}

func (s *Session) maybeSendPacketAckOrHeartbeat() {
	if s.isClientPacketSessionOpening() {
		return
	}
	now := s.clock.Now().UnixMicro()
	ackDue := s.ackOnDataRecv.Load() && now >= s.ackDeadline.Load()
	jitteredInterval := sessionHeartbeatInterval + s.heartbeatJitter
	heartbeatDue := now-s.lastTXTime.Load() > jitteredInterval.Microseconds()
	if !ackDue && !heartbeatDue {
		return
	}

	// Clear the request before reading nextRecv, so that a segment received
	// concurrently either is covered by this ACK or requests a new one.
	s.ackOnDataRecv.Store(false)
	protocol := ackServerToClient
	if s.isClient {
		protocol = ackClientToServer
	}
	s.oLock.Lock()
	ackSeg := &segment{
		metadata: &dataAckStruct{
			baseStruct: baseStruct{protocol: uint8(protocol)},
			sessionID:  s.id,
			seq:        uint32(mathext.Max(0, int(s.nextSend.Load())-1)),
			unAckSeq:   s.nextRecv.Load(),
			windowSize: s.outgoingWindow(),
		},
		transport: s.transportProtocol,
	}
	err := s.output(ackSeg, s.RemoteAddr())
	s.oLock.Unlock()
	if err != nil {
		s.failOutput(fmt.Errorf("output() failed: %w", err))
	}
	s.heartbeatJitter = randomHeartbeatJitter()
}

func (s *Session) preparePacketSegmentTx(seg *segment, now int64) {
	seg.ackCount = 0
	seg.txCount++
	seg.txTime = now
	seg.txTimeout = packetTxTimeout(s.rttStat.RTO(), seg.txCount)
	if isDataAckProtocol(seg.metadata.Protocol()) {
		das, _ := toDataAckStruct(seg.metadata)
		das.unAckSeq = s.nextRecv.Load()
	}
}

func packetTxTimeout(rto time.Duration, txCount byte) time.Duration {
	exponent := mathext.Max(0, int(txCount)-1)
	backoff := float64(rto) * math.Pow(txTimeoutBackOff, float64(exponent))
	if backoff >= float64(maxBackOffDuration) {
		return maxBackOffDuration
	}
	return time.Duration(backoff)
}

func (s *Session) canSendPacketSegment(seg *segment, txCount int) bool {
	if seg.Protocol() == closeSessionRequest {
		return s.sendBuf.Len() == 0
	}
	if s.isClientPacketSessionOpening() && isDataProtocol(seg.Protocol()) {
		return false
	}
	return txCount < s.sendWindowSize()
}

// canSendNextPacketSegment reports whether the first queued segment is
// eligible to be sent now, without mutating sendQueue notification channels.
func (s *Session) canSendNextPacketSegment(txCount int) bool {
	canSend := false
	s.sendQueue.Ascend(func(iter *segment) bool {
		canSend = s.canSendPacketSegment(iter, txCount)
		return false
	})
	return canSend
}

// nextPacketOutputDelay returns how long the packet output loop can sleep
// before it must run again.
func (s *Session) nextPacketOutputDelay() time.Duration {
	now := s.clock.Now().UnixMicro()
	var next int64 = math.MaxInt64
	if !s.isClient {
		if at := s.nextRetransmissionTime.Load(); at > 0 {
			next = mathext.Min(next, at)
		}
	} else if s.sendBuf.Len() > 0 {
		next = mathext.Min(next, s.nextRetransmissionTime.Load())
	}
	if s.isPacketCloseDrainBlocked() {
		next = mathext.Min(next, s.lastCloseProgressTime.Load()+closeDrainStallTimeout.Microseconds())
	}
	if s.isRemoteClosePending() && s.recvQueue.Remaining() > 0 {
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

func (s *Session) outgoingWindow() uint16 {
	if !s.isClient {
		return s.advertisedWindow()
	}
	return uint16(s.receiveWindowSize())
}

func (s *Session) output(seg *segment, remoteAddr net.Addr) error {
	switch s.transportProtocol {
	case common.StreamTransport:
		if err := s.conn.(*StreamUnderlay).writeOneSegment(seg); err != nil {
			return fmt.Errorf("TCPUnderlay.writeOneSegment() failed: %v", err)
		}
	case common.PacketTransport:
		if !s.isClient && isDataProtocol(seg.Protocol()) {
			das := seg.metadata.(*dataAckStruct)
			das.unAckSeq = s.nextRecv.Load()
			das.windowSize = s.advertisedWindow()
		}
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
//
// Session shutdown runs in two stages so Close() returns immediately without
// losing buffered data:
//
//  1. Closing (closingChan closed): local Read/Write calls unblock and new
//     writes fail with io.ErrClosedPipe, while background I/O loops remain
//     active to finish draining data.
//  2. Closed (closedChan closed): outbound queues are cleared, state moves to
//     sessionClosed, and I/O loops exit. recvQueue and unreadBuf are retained
//     so Read() can still drain already-received data.
//
// Outbound close:
//   - Graceful (gracefulClose): queues closeSessionRequest at the tail of
//     sendQueue.
//     Stream sessions finalize once it is written.
//     Packet sessions hold closeSessionRequest until sendBuf is empty (all
//     prior data ACKed), retransmit it up to closeRequestTxLimit until
//     closeSessionResponse arrives, and abort via closeWithError(ErrTimeout)
//     if prior data stalls without ACK or progress.
//   - Abortive (closeWithError): sends a single best-effort closeSessionRequest
//     and finalizes immediately.
//
// Inbound close:
//   - Stream sessions respond with closeSessionResponse and finalize at once.
//   - Packet sessions check whether nextRecv has reached targetSeq. If earlier
//     segments are missing, remoteCloseState enters remoteClosePending for up
//     to remoteCloseGracePeriod, finalizing with io.EOF when the gap closes or
//     io.ErrUnexpectedEOF on timeout.

func (s *Session) gracefulClose() error {
	if !s.startClosing() {
		return nil
	}

	if !s.canSendCloseRequest() || !s.isReady() {
		s.finalizeClose()
		return nil
	}

	s.oLock.Lock()
	if s.isState(sessionClosed) || s.abortRequested.Load() {
		s.oLock.Unlock()
		return nil
	}
	seg := s.newCloseSessionRequestSegment()
	inserted := s.sendQueue.Insert(seg)
	s.oLock.Unlock()

	if !inserted {
		s.sendBestEffortCloseRequest()
		s.finalizeClose()
		return nil
	}
	if s.transportProtocol == common.PacketTransport {
		s.wakePacketOutput()
	}
	return nil
}

// closeWithError aborts the session immediately, interrupting any graceful drain.
func (s *Session) closeWithError(err error) error {
	if err == nil {
		return s.gracefulClose()
	}
	if s.isClosed() {
		return nil
	}

	s.startClosing()
	if !s.isState(sessionClosed) && s.abortRequested.CompareAndSwap(false, true) {
		log.Debugf("Closing %v with error %v", s, err)
		// Stream underlay teardown passes io.ErrClosedPipe after closing the TCP
		// connection, whereas packet underlay shares the UDP socket and still notifies the peer.
		if s.transportProtocol == common.PacketTransport || !errors.Is(err, io.ErrClosedPipe) {
			s.sendBestEffortCloseRequest()
		}
	}
	s.finalizeClose()
	return nil
}

// startClosing transitions the session into the closing stage once, publishing
// lastCloseProgressTime before closingChan becomes observable.
func (s *Session) startClosing() bool {
	started := false
	s.closingOnce.Do(func() {
		started = true
		s.lastCloseProgressTime.Store(s.clock.Now().UnixMicro())
		close(s.closingChan)
	})
	return started
}

func (s *Session) isClosing() bool {
	select {
	case <-s.closingChan:
		return true
	default:
		return false
	}
}

func (s *Session) isClosed() bool {
	select {
	case <-s.closedChan:
		return true
	default:
		return false
	}
}

func (s *Session) isReady() bool {
	select {
	case <-s.ready:
		return true
	default:
		return false
	}
}

func (s *Session) noteCloseProgress() {
	if s.isClosing() {
		s.lastCloseProgressTime.Store(s.clock.Now().UnixMicro())
	}
}

func (s *Session) isCloseDrainStalled(now int64) bool {
	return s.isClosing() && now-s.lastCloseProgressTime.Load() >= closeDrainStallTimeout.Microseconds()
}

func (s *Session) markInputErr() {
	if s.inputHasErr.CompareAndSwap(false, true) {
		close(s.inputErr)
	}
}

func (s *Session) failOutput(err error) {
	log.Debugf("%v %v", s, err)
	if s.outputHasErr.CompareAndSwap(false, true) {
		close(s.outputErr)
	}
	s.closeWithError(err)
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

// newCloseSessionRequestSegment constructs a closeSessionRequest segment,
// reserving its sequence number once so abortive fallback reuses it.
// Caller must hold s.oLock.
func (s *Session) newCloseSessionRequestSegment() *segment {
	if !s.hasCloseRequestSeq {
		s.hasCloseRequestSeq = true
		s.closeRequestSeq = s.nextSend.Load()
		s.nextSend.Add(1)
	}
	seg := &segment{
		metadata: &sessionStruct{
			baseStruct: baseStruct{
				protocol: uint8(closeSessionRequest),
			},
			sessionID:  s.id,
			seq:        s.closeRequestSeq,
			statusCode: uint8(s.status),
		},
		transport: s.transportProtocol,
	}
	if p := s.block.Load(); p != nil {
		seg.block = *p
	}
	return seg
}

func (s *Session) sendBestEffortCloseRequest() {
	if s.outputHasErr.Load() || !s.canSendCloseRequest() {
		return
	}
	s.oLock.Lock()
	defer s.oLock.Unlock()
	if s.isState(sessionClosed) || s.closeRequestSent.Swap(true) {
		return
	}
	seg := s.newCloseSessionRequestSegment()
	s.sendQueue.DeleteAll()
	if err := s.output(seg, s.RemoteAddr()); err != nil {
		log.Debugf("output() failed: %v", err)
	}
}

// isPacketCloseDrainBlocked reports whether a closing packet session has
// queued segments before closeSessionRequest that cannot enter sendBuf.
func (s *Session) isPacketCloseDrainBlocked() bool {
	return s.isClosing() &&
		!s.closeRequestSent.Load() &&
		s.sendBuf.Len() == 0 &&
		s.sendQueue.Len() > 0 &&
		!s.canSendNextPacketSegment(0)
}

func (s *Session) finalizeClose() {
	s.startClosing()
	s.finalizeOnce.Do(func() {
		s.oLock.Lock()
		// Keep recvBuf and recvQueue so Read() can drain data after close.
		s.sendQueue.DeleteAll()
		s.sendBuf.DeleteAll()
		s.forwardStateTo(sessionClosed)
		s.oLock.Unlock()

		close(s.closedChan)
		log.Debugf("Closed %v", s)
		if s.conn != nil {
			metrics.CurrEstablished.Add(-1)
		}
	})
}

func (s *Session) isRemoteClosePending() bool {
	return remoteCloseState(s.remoteCloseState.Load()) == remoteClosePending
}

func (s *Session) isRemoteCloseDone() bool {
	return remoteCloseState(s.remoteCloseState.Load()) == remoteCloseDone
}

func (s *Session) remoteCloseGraceExpired() bool {
	return s.isRemoteClosePending() &&
		s.recvQueue.Remaining() > 0 &&
		s.clock.Now().UnixMicro() >= s.remoteCloseDeadline.Load()
}

func (s *Session) extendRemoteCloseDeadline() {
	s.remoteCloseDeadline.Store(s.clock.Now().UnixMicro() + s.remoteCloseGracePeriod().Microseconds())
}

// onPacketCloseRequest handles an incoming closeSessionRequest on packet transport.
func (s *Session) onPacketCloseRequest(ss *sessionStruct) error {
	state := remoteCloseState(s.remoteCloseState.Load())
	if state == remoteCloseDone {
		return nil
	}
	if s.recvQueue.Remaining() > 0 {
		if err := s.moveRecvBufToRecvQueue(); err != nil {
			return fmt.Errorf("inputClose() failed: %w", err)
		}
	}

	nextRecv := s.nextRecv.Load()
	targetSeq := s.remoteCloseTargetSeq(ss.seq)
	status := statusCode(ss.statusCode)
	if state != remoteCloseNone && status != statusQuotaExhausted {
		status = statusCode(s.remoteCloseStatus.Load())
	}
	if targetSeq <= nextRecv || status == statusQuotaExhausted {
		s.remoteCloseSeq.Store(targetSeq)
		s.remoteCloseStatus.Store(uint32(status))
		s.finishRemoteClose(status, false)
		return nil
	}

	// Earlier segments are still missing on the packet transport.
	// Publish seq, status, and deadline before remoteClosePending so the
	// output loop never observes an uninitialized grace-period deadline.
	if state == remoteCloseNone {
		s.remoteCloseSeq.Store(targetSeq)
		s.remoteCloseStatus.Store(uint32(status))
		s.extendRemoteCloseDeadline()
		if !s.remoteCloseState.CompareAndSwap(int32(remoteCloseNone), int32(remoteClosePending)) {
			return nil
		}
	} else {
		if targetSeq > s.remoteCloseSeq.Load() {
			s.remoteCloseSeq.Store(targetSeq)
		}
		if s.isRemoteCloseDone() {
			return nil
		}
	}
	if ss.seq > nextRecv {
		s.requestPacketAck()
	}
	s.wakePacketOutput()
	return nil
}

// advanceRemoteCloseOnData updates pending packet remote-close state after a
// data segment is buffered. It returns true if the remote close finished.
func (s *Session) advanceRemoteCloseOnData(seg *segment, prevNextRecv uint32) bool {
	if !s.isRemoteClosePending() {
		return false
	}
	targetSeq := s.remoteCloseTargetSeq(s.remoteCloseSeq.Load())
	if segSeq, err := seg.Seq(); err == nil && segSeq < math.MaxUint32 {
		targetSeq = mathext.Max(targetSeq, segSeq+1)
	}
	if targetSeq > s.remoteCloseSeq.Load() {
		s.remoteCloseSeq.Store(targetSeq)
	}
	curNextRecv := s.nextRecv.Load()
	if curNextRecv >= targetSeq {
		s.finishRemoteClose(statusCode(s.remoteCloseStatus.Load()), false)
		return true
	}
	if curNextRecv > prevNextRecv && s.isRemoteClosePending() {
		s.extendRemoteCloseDeadline()
		s.wakePacketOutput()
	}
	return false
}

// remoteCloseTargetSeq returns the sequence number that nextRecv must reach
// for a remote packet close to be complete without missing segments.
func (s *Session) remoteCloseTargetSeq(candidateSeq uint32) uint32 {
	targetSeq := candidateSeq
	if remoteCloseState(s.remoteCloseState.Load()) != remoteCloseNone {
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

func (s *Session) finishRemoteClose(status statusCode, truncated bool) {
	if remoteCloseState(s.remoteCloseState.Swap(int32(remoteCloseDone))) == remoteCloseDone {
		return
	}
	if truncated {
		s.markInputErr()
	}
	if err := s.sendCloseSessionResponse(); err != nil {
		log.Debugf("%v sendCloseSessionResponse() failed: %v", s, err)
	}
	s.logRemoteClose(status)
	s.finalizeClose()
}

func (s *Session) logRemoteClose(status statusCode) {
	if status == statusQuotaExhausted {
		log.Infof("Remote requested to shut down the session because user has exhausted quota")
	} else if log.IsLevelEnabled(log.TraceLevel) {
		log.Tracef("Remote requested to shut down %v", s)
	}
}

func (s *Session) sendCloseSessionResponse() error {
	s.oLock.Lock()
	resp := &segment{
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
		resp.block = *p
	}
	s.nextSend.Add(1)
	// The response will not retry unless a duplicate closeSessionRequest arrives.
	err := s.output(resp, s.RemoteAddr())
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

func deadlineToMicros(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	micros := t.UnixMicro()
	if micros == 0 {
		return 1
	}
	return micros
}

func isDeadlineExpired(deadlineMicros int64) bool {
	return deadlineMicros != 0 && time.Until(time.UnixMicro(deadlineMicros)) <= 0
}

type deadlineTimer struct {
	timer    *time.Timer
	deadline int64
}

func (d *deadlineTimer) stop() {
	if d.timer != nil {
		if !d.timer.Stop() {
			select {
			case <-d.timer.C:
			default:
			}
		}
		d.deadline = 0
	}
}

// update arms, resets, or stops the timer according to deadlineMicros.
// It avoids resetting the timer when deadlineMicros is unchanged.
// It returns expired=true if the deadline is already in the past.
func (d *deadlineTimer) update(deadlineMicros int64) (timeC <-chan time.Time, expired bool) {
	if deadlineMicros == 0 {
		d.stop()
		return nil, false
	}
	remaining := time.Until(time.UnixMicro(deadlineMicros))
	if remaining <= 0 {
		return nil, true
	}
	if d.timer == nil {
		d.timer = time.NewTimer(remaining)
		d.deadline = deadlineMicros
	} else if d.deadline != deadlineMicros {
		resetTimer(d.timer, remaining)
		d.deadline = deadlineMicros
	}
	return d.timer.C, false
}

// randomHeartbeatJitter returns a duration in [-1s, +1s] at millisecond granularity.
func randomHeartbeatJitter() time.Duration {
	jitterMs := mrand.Intn(2*sessionHeartbeatJitterMs+1) - sessionHeartbeatJitterMs
	return time.Duration(jitterMs) * time.Millisecond
}

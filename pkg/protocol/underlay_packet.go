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
	"time"

	apicommon "github.com/enfein/mieru/v3/apis/common"
	"github.com/enfein/mieru/v3/internal/bufpool"
	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/cipher"
	"github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/log"
	"github.com/enfein/mieru/v3/pkg/metrics"
	"github.com/enfein/mieru/v3/pkg/protocol/serveruser"
	"github.com/enfein/mieru/v3/pkg/replay"
	"github.com/enfein/mieru/v3/pkg/stderror"
)

const (
	packetOverhead          = cipher.DefaultNonceSize + MetadataLength + cipher.DefaultOverhead*2
	packetNonHeaderPosition = cipher.DefaultNonceSize + MetadataLength + cipher.DefaultOverhead

	idleSessionTimeout = time.Minute
)

var packetReplayCache = replay.NewCache(4*1024*1024, cipher.KeyRefreshInterval*3)

type PacketUnderlay struct {
	// ---- common fields ----
	baseUnderlay
	conn net.PacketConn

	sessionCleanTicker *time.Ticker

	// ---- client fields ----
	serverAddr net.Addr
	block      cipher.BlockCipher

	// ---- server fields ----
	serverUsers *serveruser.Registry
	endpoints   packetSessionIndex
}

var _ Underlay = &PacketUnderlay{}

// NewPacketUnderlay connects to the remote address "addr" on the network
// with packet encryption.
// "block" is the block encryption algorithm to encrypt packets.
//
// This function is only used by proxy client.
func NewPacketUnderlay(
	ctx context.Context,
	packetDialer apicommon.PacketDialer,
	resolver apicommon.DNSResolver,
	network string,
	addr string,
	mtu int,
	block cipher.BlockCipher,
	trafficPattern *appctlpb.TrafficPattern,
) (*PacketUnderlay, error) {
	switch network {
	case "udp", "udp4", "udp6":
	default:
		return nil, fmt.Errorf("network %s is not supported by packet underlay", network)
	}
	if !block.IsStateless() {
		return nil, fmt.Errorf("packet underlay block cipher must be stateless")
	}
	remoteUDPAddr, err := apicommon.ResolveUDPAddr(ctx, resolver, network, addr)
	if err != nil {
		return nil, fmt.Errorf("ResolveUDPAddr() failed: %w", err)
	}

	conn, err := packetDialer.ListenPacket(ctx, network, "", remoteUDPAddr.String())
	if err != nil {
		return nil, fmt.Errorf("ListenPacket() failed: %w", err)
	}
	u := &PacketUnderlay{
		baseUnderlay:       *newBaseUnderlay(true, mtu, trafficPattern),
		conn:               conn,
		sessionCleanTicker: time.NewTicker(sessionCleanInterval),
		serverAddr:         remoteUDPAddr,
		block:              block,
	}

	// The block cipher expires after this time.
	u.scheduler.SetRemainingTime(cipher.KeyRefreshInterval / 2)
	return u, nil
}

func (u *PacketUnderlay) String() string {
	if u.conn == nil {
		return "PacketUnderlay{}"
	}
	if u.isClient {
		return fmt.Sprintf("PacketUnderlay{local=%v, remote=%v, mtu=%v}", u.LocalAddr(), u.RemoteAddr(), u.mtu)
	} else {
		return fmt.Sprintf("PacketUnderlay{local=%v, mtu=%v}", u.LocalAddr(), u.mtu)
	}
}

func (u *PacketUnderlay) Close() error {
	u.closeMutex.Lock()
	defer u.closeMutex.Unlock()
	select {
	case <-u.done:
		return nil
	default:
	}

	if u.isClient {
		log.Debugf("Closing %v", u)
	} else {
		log.Infof("Closing %v", u) // Doesn't expose client details.
	}
	u.sessionCleanTicker.Stop()
	// Unblock any pending I/O before closing sessions.
	u.conn.SetReadDeadline(time.Now())
	u.baseUnderlay.Close()
	if !u.isClient {
		u.endpoints.mu.Lock()
		u.endpoints.sessions = nil
		u.endpoints.mu.Unlock()
	}
	// The receiver might have rearmed its idle deadline during session cleanup.
	u.conn.SetReadDeadline(time.Now())
	return nil
}

func (u *PacketUnderlay) TransportProtocol() common.TransportProtocol {
	return common.PacketTransport
}

func (u *PacketUnderlay) LocalAddr() net.Addr {
	return u.conn.LocalAddr()
}

func (u *PacketUnderlay) RemoteAddr() net.Addr {
	if u.isClient && u.serverAddr != nil {
		return u.serverAddr
	}
	return common.NilNetAddr()
}

func (u *PacketUnderlay) AddSession(s *Session, remoteAddr net.Addr) error {
	if !u.isClient {
		u.closeMutex.Lock()
		defer u.closeMutex.Unlock()
		select {
		case <-u.done:
			return io.ErrClosedPipe
		default:
		}
	}
	return u.addPacketSession(s, remoteAddr)
}

// Server callers hold closeMutex through registration and loop startup.
func (u *PacketUnderlay) addPacketSession(s *Session, remoteAddr net.Addr) error {
	if err := u.baseUnderlay.AddSession(s, remoteAddr); err != nil {
		return err
	}
	s.conn = u // override base underlay
	s.transportProtocol = u.TransportProtocol()
	s.forwardStateTo(sessionAttached)
	if !u.isClient {
		u.indexPacketSession(s)
	}
	close(s.ready)
	log.Debugf("Adding session %d to %v", s.id, u)

	s.wg.Add(2)
	go func() {
		if err := s.runInputLoop(context.Background()); err != nil && !stderror.IsEOF(err) && !stderror.IsClosed(err) {
			log.Debugf("%v runInputLoop(): %v", s, err)
		}
		s.wg.Done()
	}()
	go func() {
		if err := s.runOutputLoop(context.Background()); err != nil && !stderror.IsEOF(err) && !stderror.IsClosed(err) {
			log.Debugf("%v runOutputLoop(): %v", s, err)
		}
		s.wg.Done()
	}()
	return nil
}

func (u *PacketUnderlay) RunEventLoop(ctx context.Context) error {
	if u.conn == nil {
		return stderror.ErrNullPointer
	}
	defer u.conn.Close()

	for {
		select {
		case <-ctx.Done():
			// Session shutdown still uses the packet socket to send Close.
			u.Close()
			u.cleanSessions()
			return nil
		case <-u.done:
			u.cleanSessions()
			return nil
		case <-u.sessionCleanTicker.C:
			u.cleanSessions()
		default:
		}
		seg, addr, err := u.readOneSegment()
		if err != nil {
			// If the underlay is closing, return gracefully.
			select {
			case <-u.done:
				u.cleanSessions()
				return nil
			default:
			}
			return fmt.Errorf("readOneSegment() failed: %w", err)
		} else if seg == nil && addr == nil {
			// Timeout reading the segment, will try again later.
			continue
		}
		if log.IsLevelEnabled(log.TraceLevel) {
			log.Tracef("%v received %v from peer %v", u, seg, addr)
		}
		if isSessionProtocol(seg.metadata.Protocol()) {
			switch seg.metadata.Protocol() {
			case openSessionRequest:
				if err := u.onOpenSessionRequest(seg, addr); err != nil {
					log.Debugf("%v dropped openSessionRequest from peer %v: %v", u, addr, err)
					continue
				}
			case openSessionResponse:
				if err := u.onOpenSessionResponse(seg); err != nil {
					log.Debugf("%v dropped openSessionResponse from peer %v: %v", u, addr, err)
					continue
				}
			case closeSessionRequest, closeSessionResponse:
				if err := u.onCloseSessionWithAddr(seg, addr); err != nil {
					log.Debugf("%v dropped close session message from peer %v: %v", u, addr, err)
					continue
				}
			default:
				log.Debugf("%v dropped unrecognized session protocol %d from peer %v", u, seg.metadata.Protocol(), addr)
				continue
			}
		} else if isDataAckProtocol(seg.metadata.Protocol()) {
			das, _ := toDataAckStruct(seg.metadata)
			session, ok := u.sessionMap.Load(das.sessionID)
			if !ok {
				log.Debugf("Session %d is not registered to %v", das.sessionID, u)
				if u.isClient || seg.block != nil {
					// Request the peer to close the session.
					// Client uses u.block so it is safe when seg.block is nil.
					closeReq := &segment{
						metadata: &sessionStruct{
							baseStruct: baseStruct{
								protocol: uint8(closeSessionRequest),
							},
							sessionID:  das.sessionID,
							seq:        das.unAckSeq,
							statusCode: 0,
							payloadLen: 0,
						},
						transport: u.TransportProtocol(),
						block:     seg.block,
					}
					if err := u.writeOneSegment(closeReq, addr); err != nil {
						return fmt.Errorf("writeOneSegment() failed: %w", err)
					}
				}
				continue
			}
			u.dispatchPacketData(session.(*Session), seg)
		} else {
			log.Debugf("Ignore unknown protocol %d", seg.metadata.Protocol())
		}
	}
}

func (u *PacketUnderlay) onOpenSessionRequest(seg *segment, remoteAddr net.Addr) error {
	if u.isClient {
		return stderror.ErrInvalidOperation
	}

	// Serialize admission with other opens and Close. Consumers only remove
	// ready sessions, so an available slot remains reserved until dispatch.
	u.closeMutex.Lock()
	defer u.closeMutex.Unlock()
	select {
	case <-u.done:
		return io.ErrClosedPipe
	default:
	}

	// Create a new session.
	sessionID := seg.metadata.(*sessionStruct).sessionID
	if sessionID == 0 {
		// 0 is reserved and can't be used.
		return fmt.Errorf("reserved session ID %d is used", sessionID)
	}
	_, found := u.sessionMap.Load(sessionID)
	if found {
		log.Debugf("%v received openSessionRequest, but session ID %d is already used", u, sessionID)
		return nil
	}
	if len(u.readySessions) == cap(u.readySessions) {
		udpAcceptQueueDrops.Add(1)
		// Do not register, acknowledge or authenticate an unadmitted session.
		// The client can retransmit its open request after Accept frees space,
		// while this shared receiver keeps processing existing sessions.
		return fmt.Errorf("session accept backlog is full: %w", stderror.ErrNotReady)
	}
	session := newSessionWithServerUserPolicy(sessionID, false, u.MTU(), seg.serverUserPolicy, nil, u.trafficPattern)
	// Publish the already authenticated context before admitting a writer.
	// The application may write and close immediately after Accept.
	if seg.block != nil {
		session.block.Store(&seg.block)
	}
	if err := u.addPacketSession(session, remoteAddr); err != nil {
		return err
	}
	if !u.deliverSegmentToSession(session, seg) {
		u.endpoints.remove(session)
		u.baseUnderlay.RemoveSession(session)
		return fmt.Errorf("failed to deliver open session request for session %d", sessionID)
	}
	select {
	case u.readySessions <- session:
	case <-u.done:
		return io.ErrClosedPipe
	}
	u.commitServerUserAuthentication(seg)
	return nil
}

// commitServerUserAuthentication is the single UDP cache-recording point. The
// open-session handler invokes it only after new-session parsing and dispatch
// succeed.
func (u *PacketUnderlay) commitServerUserAuthentication(seg *segment) {
	if seg == nil || !seg.serverUserAuthentication.Valid() {
		return
	}
	seg.serverUserAuthentication.Record()
}

func (u *PacketUnderlay) onOpenSessionResponse(seg *segment) error {
	if !u.isClient {
		return stderror.ErrInvalidOperation
	}

	sessionID := seg.metadata.(*sessionStruct).sessionID
	session, found := u.sessionMap.Load(sessionID)
	if !found {
		return fmt.Errorf("session ID %d is not found", sessionID)
	}
	if !u.deliverSegmentToSession(session.(*Session), seg) && log.IsLevelEnabled(log.TraceLevel) {
		log.Tracef("%v ignored openSessionResponse segment for closed session %d", u, sessionID)
	}
	return nil
}

func (u *PacketUnderlay) onCloseSession(seg *segment) error {
	return u.onCloseSessionWithAddr(seg, nil)
}

func (u *PacketUnderlay) onCloseSessionWithAddr(seg *segment, addr net.Addr) error {
	ss := seg.metadata.(*sessionStruct)
	sessionID := ss.sessionID
	session, found := u.sessionMap.Load(sessionID)
	if !found {
		if log.IsLevelEnabled(log.TraceLevel) {
			log.Tracef("%v received close session request or response, but session ID %d is not found", u, sessionID)
		}
		if ss.Protocol() == closeSessionRequest && (u.isClient || seg.block != nil) {
			u.replyCloseSessionResponse(sessionID, 0, addr, seg.block)
		}
		return nil
	}
	s := session.(*Session)
	if !u.isClient && !s.isClosed() {
		// Data dispatch leaves space for both sides' close retries. Even a
		// flood of duplicate controls must not block the shared receiver or
		// elicit an early response while the session is still draining.
		select {
		case s.recvChan <- seg:
			return nil
		case <-s.closedChan:
		case <-u.done:
			return nil
		default:
			udpCloseQueueDrops.Add(1)
			return nil
		}
	} else if u.isClient && u.deliverSegmentToSession(s, seg) {
		return nil
	}
	if log.IsLevelEnabled(log.TraceLevel) {
		log.Tracef("%v ignored closeSessionRequest or closeSessionResponse segment for closed session %d", u, sessionID)
	}
	if ss.Protocol() == closeSessionRequest {
		targetAddr := addr
		if common.IsNilNetAddr(targetAddr) {
			targetAddr = s.RemoteAddr()
		}
		block := seg.block
		if block == nil {
			if p := s.block.Load(); p != nil {
				block = *p
			}
		}
		u.replyCloseSessionResponse(sessionID, s.nextSend.Load(), targetAddr, block)
	}
	return nil
}

func (u *PacketUnderlay) replyCloseSessionResponse(sessionID, seq uint32, addr net.Addr, block cipher.BlockCipher) {
	if u.conn == nil || common.IsNilNetAddr(addr) {
		return
	}
	select {
	case <-u.done:
		return
	default:
	}
	resp := &segment{
		metadata: &sessionStruct{
			baseStruct: baseStruct{
				protocol: uint8(closeSessionResponse),
			},
			sessionID:  sessionID,
			seq:        seq,
			statusCode: uint8(statusOK),
			payloadLen: 0,
		},
		transport: u.TransportProtocol(),
		block:     block,
	}
	if err := u.writeOneSegment(resp, addr); err != nil {
		log.Debugf("%v writeOneSegment(closeSessionResponse) failed: %v", u, err)
	}
}

func (u *PacketUnderlay) readOneSegment() (*segment, net.Addr, error) {
	// Peer MTUs may differ. Server AEAD opens allocate fresh plaintext,
	// metadata is decoded into values and replay retains only a hash and tag.
	// No segment retains any of the wire bytes after this call.
	var wire []byte
	if !u.isClient {
		buf := bufpool.Acquire(1500)
		defer buf.Release()
		wire = buf.Bytes()
	}
	for {
		select {
		case <-u.done:
			return nil, nil, io.ErrClosedPipe
		default:
		}

		b := wire
		if u.isClient {
			b = make([]byte, 1500)
		}
		common.SetReadTimeout(u.conn, readOneSegmentTimeout)
		// Close may have finished while the idle deadline was being set.
		select {
		case <-u.done:
			return nil, nil, io.ErrClosedPipe
		default:
		}
		n, addr, err := u.conn.ReadFrom(b)
		if err != nil {
			if stderror.IsTimeout(err) {
				// No UDP packet received. Caller will retry.
				return nil, nil, nil
			}
			select {
			case <-u.done:
				return nil, nil, io.ErrClosedPipe
			default:
			}
			return nil, nil, fmt.Errorf("ReadFrom() failed: %w", err)
		}
		if u.isClient && addr.String() != u.serverAddr.String() {
			UnderlayUnsolicitedUDP.Add(1)
			if log.IsLevelEnabled(log.TraceLevel) {
				log.Tracef("%v received unsolicited packet from %v", u, addr)
			}
			continue
		}
		if n < packetNonHeaderPosition {
			UnderlayMalformedUDP.Add(1)
			if log.IsLevelEnabled(log.TraceLevel) {
				log.Tracef("%v received packet from %v with only %d bytes, which is too short", u, addr, n)
			}
			continue
		}
		b = b[:n]
		u.inBytes.Add(int64(n))
		if u.isClient {
			metrics.DownloadBytes.Add(int64(n))
		} else {
			metrics.UploadBytes.Add(int64(n))
		}

		// Read encrypted metadata.
		encryptedMeta := b[:packetNonHeaderPosition]
		isNewSessionReplay := false
		endpoint := addr.String()
		if packetReplayCache.IsDuplicate(encryptedMeta[:cipher.DefaultOverhead], endpoint) {
			replay.NewSession.Add(1)
			isNewSessionReplay = true
		}
		nonce := encryptedMeta[:cipher.DefaultNonceSize]

		// Decrypt metadata.
		var decryptedMeta []byte
		var blockCipher cipher.BlockCipher
		var matchedPolicy serveruser.Policy
		var authentication serveruser.Authentication
		if u.isClient {
			decryptedMeta, err = u.block.Decrypt(encryptedMeta)
			cipher.ClientDirectDecrypt.Add(1)
			if err != nil {
				cipher.ClientFailedDirectDecrypt.Add(1)
				if log.IsLevelEnabled(log.TraceLevel) {
					log.Tracef("%v Decrypt() failed with packet from %v", u, addr)
				}
				continue
			}
		} else {
			var decrypted bool
			var err error
			// Try existing sessions.
			decryptedMeta, blockCipher, matchedPolicy, decrypted = u.tryDecryptExistingSession(encryptedMeta, endpoint)

			if !decrypted {
				// Consult source-IP candidates only after the exact endpoint misses.
				cipher.ServerIterateDecrypt.Add(1)
				source := serveruser.SourceFromAddr(addr)
				blockCipher, decryptedMeta, authentication, err = u.serverTryDecryptMetadataForNewSession(encryptedMeta, source)
				if err == nil {
					decrypted = true
					matchedPolicy = authentication.Policy()
				}
			}
			if !decrypted {
				cipher.ServerFailedIterateDecrypt.Add(1)
				if isNewSessionReplay {
					log.Debugf("found possible replay attack in %v from %v", u, addr)
				} else if log.IsLevelEnabled(log.TraceLevel) {
					log.Tracef("%v TryDecrypt() failed with packet from %v", u, addr)
				}
				continue
			} else {
				if blockCipher == nil {
					panic("PacketUnderlay readOneSegment(): block cipher is nil after decryption is successful")
				}
				if isNewSessionReplay {
					replay.NewSessionDecrypted.Add(1)
					log.Debugf("found possible replay attack with payload decrypted in %v from %v", u, addr)
					continue
				}
			}
		}
		if len(decryptedMeta) != MetadataLength {
			log.Debugf("decrypted metadata size %d is unexpected", len(decryptedMeta))
			continue
		}

		// Read payload and construct segment.
		var seg *segment
		p := decryptedMeta[0]
		if isSessionProtocol(protocolType(p)) {
			ss := &sessionStruct{}
			if err := ss.Unmarshal(decryptedMeta); err != nil {
				log.Debugf("%v Unmarshal() to sessionStruct failed: %v", u, err)
				continue
			}
			seg, err = u.parseSessionSegment(ss, nonce, b[packetNonHeaderPosition:], blockCipher)
			if err != nil {
				log.Debugf("%v parseSessionSegment() failed: %v", u, err)
				continue
			}
			if blockCipher != nil {
				seg.block = blockCipher
				seg.serverUserPolicy = matchedPolicy
			}
			if authentication.Valid() {
				if err := validateServerSegmentDirection(seg); err != nil {
					log.Debugf("%v dropped invalid new session from %v: %v", u, addr, err)
					continue
				}
				if seg.metadata.Protocol() == openSessionRequest {
					if err := validateNewServerSessionSegment(seg); err != nil {
						log.Debugf("%v dropped invalid new session from %v: %v", u, addr, err)
						continue
					}
					seg.serverUserAuthentication = authentication
				}
			}
			return seg, addr, nil
		} else if isDataAckProtocol(protocolType(p)) {
			das := &dataAckStruct{}
			if err := das.Unmarshal(decryptedMeta); err != nil {
				log.Debugf("%v Unmarshal() to dataAckStruct failed: %v", u, err)
				continue
			}
			seg, err = u.parseDataAckSegment(das, nonce, b[packetNonHeaderPosition:], blockCipher)
			if err != nil {
				log.Debugf("%v parseDataAckSegment() failed: %v", u, err)
				continue
			}
			if blockCipher != nil {
				seg.block = blockCipher
				seg.serverUserPolicy = matchedPolicy
			}
			if authentication.Valid() {
				if err := validateServerSegmentDirection(seg); err != nil {
					log.Debugf("%v dropped invalid new session from %v: %v", u, addr, err)
					continue
				}
			}
			return seg, addr, nil
		} else {
			log.Debugf("%v unable to handle unknown protocol %d", u, p)
			continue
		}
	}
}

func (u *PacketUnderlay) parseSessionSegment(ss *sessionStruct, nonce, remaining []byte, blockCipher cipher.BlockCipher) (*segment, error) {
	var decryptedPayload []byte
	var err error

	if ss.payloadLen > 0 {
		if len(remaining) < int(ss.payloadLen)+cipher.DefaultOverhead {
			return nil, fmt.Errorf("payload: received incomplete packet")
		}
		if blockCipher == nil {
			if u.isClient {
				blockCipher = u.block
			} else {
				panic("PacketUnderlay readSessionSegment(): block is nil")
			}
		}
		encryptedPayload := remaining[:ss.payloadLen+cipher.DefaultOverhead]
		decryptedPayload, err = blockCipher.DecryptWithNonce(encryptedPayload, nonce)
		if u.isClient {
			cipher.ClientDirectDecrypt.Add(1)
		} else {
			cipher.ServerDirectDecrypt.Add(1)
		}
		if err != nil {
			if u.isClient {
				cipher.ClientFailedDirectDecrypt.Add(1)
			} else {
				cipher.ServerFailedDirectDecrypt.Add(1)
			}
			return nil, fmt.Errorf("DecryptWithNonce() failed: %w", err)
		}
		if int(ss.payloadLen)+cipher.DefaultOverhead+int(ss.suffixLen) != len(remaining) {
			return nil, fmt.Errorf("padding: size not match")
		}
	} else {
		if int(ss.suffixLen) != len(remaining) {
			return nil, fmt.Errorf("padding: size not match")
		}
	}

	return &segment{
		metadata:  ss,
		payload:   decryptedPayload,
		transport: common.PacketTransport,
	}, nil
}

func (u *PacketUnderlay) parseDataAckSegment(das *dataAckStruct, nonce, remaining []byte, blockCipher cipher.BlockCipher) (*segment, error) {
	var decryptedPayload []byte
	var err error

	if isLowEntropyProtocol(das.Protocol()) {
		if err := validateLowEntropyDataAckMetadata(das); err != nil {
			return nil, err
		}
	}
	if das.prefixLen > 0 {
		if int(das.prefixLen) > len(remaining) {
			return nil, fmt.Errorf("padding: prefix length %d exceeds remaining packet size %d", das.prefixLen, len(remaining))
		}
		remaining = remaining[das.prefixLen:]
	}
	if das.payloadLen > 0 {
		wirePayloadLen := int(das.payloadLen) + cipher.DefaultOverhead
		if len(remaining) < wirePayloadLen {
			return nil, fmt.Errorf("payload: received incomplete packet")
		}
		if len(remaining) != wirePayloadLen+int(das.suffixLen) {
			return nil, fmt.Errorf("padding: size not match")
		}
		if blockCipher == nil {
			if u.isClient {
				blockCipher = u.block
			} else {
				panic("PacketUnderlay readDataAckSegment(): block is nil")
			}
		}
		encryptedPayload := remaining[:wirePayloadLen]
		if isLowEntropyProtocol(das.Protocol()) {
			encryptedPayload, err = decodeLowEntropyEncryptedPayload(encryptedPayload, das)
			if err != nil {
				return nil, fmt.Errorf("decode low entropy payload failed: %w", err)
			}
		}
		decryptedPayload, err = blockCipher.DecryptWithNonce(encryptedPayload, nonce)
		if u.isClient {
			cipher.ClientDirectDecrypt.Add(1)
		} else {
			cipher.ServerDirectDecrypt.Add(1)
		}
		if err != nil {
			if u.isClient {
				cipher.ClientFailedDirectDecrypt.Add(1)
			} else {
				cipher.ServerFailedDirectDecrypt.Add(1)
			}
			return nil, fmt.Errorf("DecryptWithNonce() failed: %w", err)
		}
	} else {
		if int(das.suffixLen) != len(remaining) {
			return nil, fmt.Errorf("padding: size not match")
		}
	}

	return &segment{
		metadata:  das,
		payload:   decryptedPayload,
		transport: common.PacketTransport,
	}, nil
}

func (u *PacketUnderlay) writeOneSegment(seg *segment, addr net.Addr) error {
	if seg == nil {
		return stderror.ErrNullPointer
	}
	if u.isClient && addr.String() != u.serverAddr.String() {
		return fmt.Errorf("can't write to %v, server address is %v", addr, u.serverAddr)
	}

	if u.isClient {
		u.sendMutex.Lock()
		defer u.sendMutex.Unlock()
	}

	var blockCipher cipher.BlockCipher
	if u.isClient {
		if u.block == nil {
			panic(fmt.Sprintf("%v cipher block is not ready", u))
		} else {
			blockCipher = u.block
		}
	} else {
		if seg.block != nil {
			blockCipher = seg.block
		} else {
			sessionID, err := seg.SessionID()
			if err != nil {
				return fmt.Errorf("%v SessionID() failed: %v", seg, err)
			}
			session, ok := u.sessionMap.Load(sessionID)
			if !ok {
				return fmt.Errorf("session %d not found", sessionID)
			}
			s := session.(*Session)
			if p := s.block.Load(); p == nil {
				// stderror.ErrNotReady is needed to trigger stderror.ShouldRetry.
				return fmt.Errorf("%v cipher block is not ready, please try again later: %w", s, stderror.ErrNotReady)
			} else {
				blockCipher = *p
			}
		}
	}

	if blockCipher == nil {
		panic(fmt.Sprintf("%v cipher block is not ready", u))
	}

	var packet encodedPacket
	err := u.encodePacket(seg, blockCipher, &packet)
	if packet.buf != nil {
		defer packet.buf.Release()
	}
	if err != nil {
		return err
	}
	// Session.oLock orders data, ACKs and close; stateless encryption is
	// complete and each writer owns its buffer until WriteTo returns.
	data := packet.buf.Bytes()
	if _, err := u.conn.WriteTo(data, addr); err != nil {
		return fmt.Errorf("WriteTo() failed: %w", err)
	}
	u.outBytes.Add(int64(len(data)))
	if u.isClient {
		metrics.UploadBytes.Add(int64(len(data)))
	} else {
		metrics.DownloadBytes.Add(int64(len(data)))
	}
	metrics.OutputPaddingBytes.Add(int64(packet.padding))
	if packet.lowEntropyPadding > 0 {
		metrics.OutputLowEntropyPaddingBytes.Add(int64(packet.lowEntropyPadding))
	}
	return nil
}

type encodedPacket struct {
	buf                        *bufpool.Buffer
	padding, lowEntropyPadding int
}

// The caller releases packet.buf even if encoding fails after allocation.
func (u *PacketUnderlay) encodePacket(seg *segment, blockCipher cipher.BlockCipher, packet *encodedPacket) error {
	if !u.isClient {
		u.sendMutex.Lock()
		defer u.sendMutex.Unlock()
	}

	if ss, ok := toSessionStruct(seg.metadata); ok {
		maxPaddingSize := maxPaddingSizeWithTrafficPattern(u.mtu, u.TransportProtocol(), int(ss.payloadLen), 0, u.trafficPattern, endPadding)
		padding := newPadding(
			buildRecommendedPaddingOpts(maxPaddingSize, packetOverhead+int(ss.payloadLen), blockCipher.BlockContext().UserName),
		)
		ss.suffixLen = uint8(len(padding))
		if log.IsLevelEnabled(log.TraceLevel) {
			log.Tracef("%v is sending %v", u, seg)
		}

		plaintextMetadata := seg.metadata.Marshal()
		encryptedMetadataLen := len(plaintextMetadata) + blockCipher.NonceSize() + blockCipher.Overhead()
		encryptedPayloadLen := 0
		if len(seg.payload) > 0 {
			encryptedPayloadLen = len(seg.payload) + blockCipher.Overhead()
		}
		packet.buf = bufpool.Acquire(encryptedMetadataLen + encryptedPayloadLen + len(padding))
		dataToSend := packet.buf.Bytes()
		if err := blockCipher.Encrypt(dataToSend[:0], plaintextMetadata); err != nil {
			return fmt.Errorf("Encrypt() failed: %w", err)
		}
		nonce := dataToSend[:blockCipher.NonceSize()]
		offset := encryptedMetadataLen
		if len(seg.payload) > 0 {
			if err := blockCipher.EncryptWithNonce(dataToSend[offset:offset], nonce, seg.payload); err != nil {
				return fmt.Errorf("EncryptWithNonce() failed: %w", err)
			}
			offset += encryptedPayloadLen
		}
		copy(dataToSend[offset:], padding)
		packet.padding = len(padding)
	} else if das, ok := toDataAckStruct(seg.metadata); ok {
		lowEntropy := isLowEntropyProtocol(das.Protocol())
		if lowEntropy {
			if err := prepareLowEntropyDataAckForSend(das, len(seg.payload)); err != nil {
				return fmt.Errorf("prepare low entropy payload failed: %w", err)
			}
		}
		padding1 := newPadding(paddingOpts{
			maxLen: maxPaddingSizeWithTrafficPattern(u.mtu, u.TransportProtocol(), int(das.payloadLen), 0, u.trafficPattern, middlePadding),
			ascii:  &asciiPaddingOpts{},
		})
		padding2 := newPadding(paddingOpts{
			maxLen: maxPaddingSizeWithTrafficPattern(u.mtu, u.TransportProtocol(), int(das.payloadLen), len(padding1), u.trafficPattern, endPadding),
			ascii:  &asciiPaddingOpts{},
		})
		das.prefixLen = uint8(len(padding1))
		das.suffixLen = uint8(len(padding2))
		if log.IsLevelEnabled(log.TraceLevel) {
			log.Tracef("%v is sending %v", u, seg)
		}

		plaintextMetadata := seg.metadata.Marshal()
		encryptedMetadataLen := len(plaintextMetadata) + blockCipher.NonceSize() + blockCipher.Overhead()
		wirePayloadLen := 0
		if len(seg.payload) > 0 {
			wirePayloadLen = len(seg.payload) + blockCipher.Overhead()
			if lowEntropy {
				wirePayloadLen = int(das.payloadLen) + blockCipher.Overhead()
			}
		}
		packet.buf = bufpool.Acquire(encryptedMetadataLen + len(padding1) + wirePayloadLen + len(padding2))
		dataToSend := packet.buf.Bytes()
		if err := blockCipher.Encrypt(dataToSend[:0], plaintextMetadata); err != nil {
			return fmt.Errorf("Encrypt() failed: %w", err)
		}
		nonce := dataToSend[:blockCipher.NonceSize()]
		offset := encryptedMetadataLen
		offset += copy(dataToSend[offset:], padding1)
		if len(seg.payload) > 0 {
			if err := blockCipher.EncryptWithNonce(dataToSend[offset:offset], nonce, seg.payload); err != nil {
				return fmt.Errorf("EncryptWithNonce() failed: %w", err)
			}
			if lowEntropy {
				encryptedPayloadLen := len(seg.payload) + blockCipher.Overhead()
				encryptedPayload, err := encodeLowEntropyEncryptedPayload(dataToSend[offset:offset+encryptedPayloadLen], das)
				if err != nil {
					return fmt.Errorf("encode low entropy payload failed: %w", err)
				}
				copy(dataToSend[offset:], encryptedPayload)
			}
			offset += wirePayloadLen
		}
		copy(dataToSend[offset:], padding2)
		if lowEntropy && len(dataToSend) > u.mtu {
			return fmt.Errorf("low entropy datagram length %d exceeds MTU %d", len(dataToSend), u.mtu)
		}
		packet.padding = len(padding1) + len(padding2)
		if lowEntropy {
			packet.lowEntropyPadding = int(das.payloadLen) - int(das.extractedPayloadLen)
		}
	} else {
		return stderror.ErrInvalidArgument
	}
	return nil
}

// serverTryDecryptMetadataForNewSession attempts to decrypt metadata for an
// unknown session using the source cache before the full user registry.
func (u *PacketUnderlay) serverTryDecryptMetadataForNewSession(encryptedMeta []byte, source serveruser.Source) (cipher.BlockCipher, []byte, serveruser.Authentication, error) {
	if u.serverUsers == nil {
		return nil, nil, serveruser.Authentication{}, fmt.Errorf("server user registry is nil")
	}
	matchedBlock, decryptedMetadata, authentication, err := u.serverUsers.Discover(encryptedMeta, source, false)
	if err != nil {
		return nil, nil, serveruser.Authentication{}, err
	}

	if u.trafficPattern != nil {
		matchedBlock.SetNoncePattern(u.trafficPattern.GetNonce())
	}
	return matchedBlock, decryptedMetadata, authentication, nil
}

func (u *PacketUnderlay) cleanSessions() {
	u.sessionMap.Range(func(k, v any) bool {
		session := v.(*Session)
		select {
		case <-session.closedChan:
			if log.IsLevelEnabled(log.TraceLevel) {
				log.Tracef("Found closed %v", session)
			}
			if err := u.RemoveSession(session); err != nil {
				log.Debugf("%v RemoveSession() failed: %v", u, err)
			}
			return true
		default:
		}
		if session.clock.Now().UnixMicro()-session.lastRXTime.Load() > idleSessionTimeout.Microseconds() {
			log.Debugf("Found idle %v", session)
			if err := u.RemoveSession(session); err != nil {
				log.Debugf("%v RemoveSession() failed: %v", u, err)
			}
		}
		return true
	})
}

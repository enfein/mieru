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

package cipher

import (
	"container/list"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"sync"

	"golang.org/x/crypto/blowfish"
	"golang.org/x/crypto/chacha20"
	"golang.org/x/crypto/hkdf"
)

const (
	// MasterKeySizeV4 is the byte length of a v4 user masterKey.
	MasterKeySizeV4 = 32

	// HashedPasswordLenV4 is the exact hex-encoded length of User.hashedPasswordV4 (64 hex chars).
	HashedPasswordLenV4 = MasterKeySizeV4 * 2

	// DefaultMasterKeyCacheCapacityV4 is the default entry limit of the client masterKey LRU cache.
	DefaultMasterKeyCacheCapacityV4 = 256

	bcryptCostV4          = 10
	bcryptRoundsV4        = 1 << bcryptCostV4
	bcryptEncryptRoundsV4 = 64
	bcryptPwLabelV4       = "mieru-v4-bcrypt-pw\x00"
	bcryptSaltLabelV4     = "mieru-v4-bcrypt-salt\x00"
	bcryptPlaintextV4     = "OxychromaticBlowfishSwatDynamite"

	userHintLabelV4   = "mieru-v4-user-hint"
	nonceMasksLabelV4 = "mieru-v4-nonce-masks"
	epochBaseLabelV4  = "mieru-v4-epoch-base"
	epochLabelV4      = "mieru-v4-epoch"
	hsC2SLabelV4      = "mieru-v4-hs-c2s"
	earlyDataLabelV4  = "mieru-v4-0rtt-aead"
	thTCPLabelV4      = "mieru-v4-th-tcp\x00"
	thUDPLabelV4      = "mieru-v4-th-udp\x00"
	shPRKLabelV4      = "mieru-v4-sh-prk"
	shNonceLabelV4    = "mieru-v4-sh-nonce"
	shArmorLabelV4    = "mieru-v4-sh-armor"
	shAEADLabelV4     = "mieru-v4-sh-aead"
	appC2SLabelV4     = "mieru-v4-app-c2s"
	appS2CLabelV4     = "mieru-v4-app-s2c"
	armorC2SLabelV4   = "mieru-v4-armor-c2s"
	armorS2CLabelV4   = "mieru-v4-armor-s2c"
	hpC2SLabelV4      = "mieru-v4-hp-c2s"
	hpS2CLabelV4      = "mieru-v4-hp-s2c"
	roamLabelV4       = "mieru-v4-roam"
	rekeyLabelV4      = "mieru-v4-rekey"
	asciiLinesLabelV4 = "mieru-v4-ascii-lines\x00"
	asciiRekeyLabelV4 = "mieru-v4-ascii-rekey\x00"
)

func checkUsernameLenV4(username []byte) {
	if len(username) > math.MaxUint16 {
		panic(fmt.Sprintf("cipher: username length %d exceeds maximum %d", len(username), math.MaxUint16))
	}
}

// DeriveMasterKeyV4 deterministically derives a 256-bit v4 masterKey from raw
// UTF-8 username and password bytes via EksBlowfish (cost = 10, 1024 rounds)
// followed by HKDF-Extract with SHA-256.
//
// It panics if len(username) exceeds 65535.
func DeriveMasterKeyV4(username, password []byte) [MasterKeySizeV4]byte {
	checkUsernameLenV4(username)

	var pwDigest [sha512.Size]byte
	var saltDigest [sha512.Size]byte
	var buf [32]byte
	var ikm [64]byte
	var prk []byte
	var c *blowfish.Cipher

	h := sha512.New()
	defer func() {
		h.Reset()
		ZeroBytes(pwDigest[:])
		ZeroBytes(saltDigest[:])
		ZeroBytes(buf[:])
		ZeroBytes(ikm[:])
		ZeroBytes(prk)
		if c != nil {
			*c = blowfish.Cipher{}
		}
	}()

	h.Write([]byte(bcryptPwLabelV4))
	h.Write(password)
	h.Sum(pwDigest[:0])

	h.Reset()
	h.Write([]byte(bcryptSaltLabelV4))
	var ulen [2]byte
	binary.BigEndian.PutUint16(ulen[:], uint16(len(username)))
	h.Write(ulen[:])
	h.Write(username)
	h.Sum(saltDigest[:0])

	var err error
	c, err = blowfish.NewSaltedCipher(pwDigest[:], saltDigest[:])
	if err != nil {
		panic("cipher: blowfish.NewSaltedCipher failed: " + err.Error())
	}
	for i := 0; i < bcryptRoundsV4; i++ {
		blowfish.ExpandKey(pwDigest[:], c)
		blowfish.ExpandKey(saltDigest[:], c)
	}

	copy(buf[:], bcryptPlaintextV4)
	for b := 0; b < len(buf); b += blowfish.BlockSize {
		block := buf[b : b+blowfish.BlockSize]
		for i := 0; i < bcryptEncryptRoundsV4; i++ {
			c.Encrypt(block, block)
		}
	}

	copy(ikm[:32], buf[:])
	copy(ikm[32:], pwDigest[:32])
	prk = hkdf.Extract(sha256.New, ikm[:], saltDigest[:32])

	var masterKey [MasterKeySizeV4]byte
	copy(masterKey[:], prk)
	return masterKey
}

// FormatHashedPasswordV4 encodes a 32-byte v4 masterKey as a 64-character lowercase hex string.
func FormatHashedPasswordV4(masterKey [MasterKeySizeV4]byte) string {
	var out [HashedPasswordLenV4]byte
	hex.Encode(out[:], masterKey[:])
	return string(out[:])
}

// ParseHashedPasswordV4 parses a 64-character hex string into a 32-byte v4 masterKey.
// Hex digits are parsed case-insensitively.
func ParseHashedPasswordV4(hashed string) ([MasterKeySizeV4]byte, error) {
	var key [MasterKeySizeV4]byte
	if len(hashed) != HashedPasswordLenV4 {
		return key, fmt.Errorf("invalid v4 hashed password length %d, want %d", len(hashed), HashedPasswordLenV4)
	}
	n, err := hex.Decode(key[:], []byte(hashed))
	if err != nil || n != MasterKeySizeV4 {
		ZeroBytes(key[:])
		if err != nil {
			return key, fmt.Errorf("invalid v4 hashed password hex: %w", err)
		}
		return key, fmt.Errorf("invalid v4 hashed password decoded length %d, want %d", n, MasterKeySizeV4)
	}
	return key, nil
}

type masterKeyCacheKeyV4 struct {
	username string
	pwHash   [sha256.Size]byte
}

type masterKeyLRUEntryV4 struct {
	key       masterKeyCacheKeyV4
	masterKey [MasterKeySizeV4]byte
}

type masterKeyInflightV4 struct {
	done      chan struct{}
	masterKey [MasterKeySizeV4]byte
}

// MasterKeyCacheV4 is a concurrency-safe LRU cache with in-flight derivation
// deduplication keyed by (username, SHA256(password)).
type MasterKeyCacheV4 struct {
	capacity int
	derive   func(username, password []byte) [MasterKeySizeV4]byte
	onWait   func() // optional test hook invoked when waiting on an in-flight call

	mu       sync.Mutex
	entries  map[masterKeyCacheKeyV4]*list.Element
	lru      *list.List
	inflight map[masterKeyCacheKeyV4]*masterKeyInflightV4
}

// NewMasterKeyCacheV4 creates a MasterKeyCacheV4 with the given LRU capacity.
// Non-positive capacities default to DefaultMasterKeyCacheCapacityV4 (256).
func NewMasterKeyCacheV4(capacity int) *MasterKeyCacheV4 {
	return newMasterKeyCacheV4(capacity, DeriveMasterKeyV4)
}

func newMasterKeyCacheV4(capacity int, derive func(username, password []byte) [MasterKeySizeV4]byte) *MasterKeyCacheV4 {
	if capacity <= 0 {
		capacity = DefaultMasterKeyCacheCapacityV4
	}
	if derive == nil {
		derive = DeriveMasterKeyV4
	}
	return &MasterKeyCacheV4{
		capacity: capacity,
		derive:   derive,
		entries:  make(map[masterKeyCacheKeyV4]*list.Element),
		lru:      list.New(),
		inflight: make(map[masterKeyCacheKeyV4]*masterKeyInflightV4),
	}
}

// GetOrDerive returns the cached v4 masterKey for (username, password), or
// derives and caches it while deduplicating concurrent derivations for the
// same credentials.
//
// It panics if len(username) exceeds 65535.
func (c *MasterKeyCacheV4) GetOrDerive(username, password []byte) [MasterKeySizeV4]byte {
	checkUsernameLenV4(username)

	cacheKey := masterKeyCacheKeyV4{
		username: string(username),
		pwHash:   sha256.Sum256(password),
	}

	c.mu.Lock()
	if elem, ok := c.entries[cacheKey]; ok {
		c.lru.MoveToFront(elem)
		mk := elem.Value.(*masterKeyLRUEntryV4).masterKey
		c.mu.Unlock()
		return mk
	}
	if existing, ok := c.inflight[cacheKey]; ok {
		c.mu.Unlock()
		if c.onWait != nil {
			c.onWait()
		}
		<-existing.done
		return existing.masterKey
	}

	call := &masterKeyInflightV4{
		done: make(chan struct{}),
	}
	c.inflight[cacheKey] = call
	c.mu.Unlock()

	mk := c.derive(username, password)
	call.masterKey = mk

	c.mu.Lock()
	delete(c.inflight, cacheKey)
	if elem, ok := c.entries[cacheKey]; ok {
		elem.Value.(*masterKeyLRUEntryV4).masterKey = mk
		c.lru.MoveToFront(elem)
	} else {
		entry := &masterKeyLRUEntryV4{
			key:       cacheKey,
			masterKey: mk,
		}
		elem := c.lru.PushFront(entry)
		c.entries[cacheKey] = elem
		for c.lru.Len() > c.capacity {
			oldest := c.lru.Back()
			if oldest == nil {
				break
			}
			c.lru.Remove(oldest)
			oldEntry := oldest.Value.(*masterKeyLRUEntryV4)
			delete(c.entries, oldEntry.key)
			ZeroBytes(oldEntry.masterKey[:])
			ZeroBytes(oldEntry.key.pwHash[:])
		}
	}
	c.mu.Unlock()
	close(call.done)

	return mk
}

// Len returns the number of entries currently stored in the cache.
func (c *MasterKeyCacheV4) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lru.Len()
}

var clientMasterKeyCacheV4 = NewMasterKeyCacheV4(DefaultMasterKeyCacheCapacityV4)

// DeriveMasterKeyCachedV4 derives a v4 masterKey using the process-wide
// 256-entry LRU and in-flight-deduplicated client cache.
func DeriveMasterKeyCachedV4(username, password []byte) [MasterKeySizeV4]byte {
	return clientMasterKeyCacheV4.GetOrDerive(username, password)
}

func checkTransportByteV4(transportByte uint8) {
	if transportByte != TransportTCPV4 && transportByte != TransportUDPV4 {
		panic(fmt.Sprintf("cipher: invalid v4 transportByte 0x%02x", transportByte))
	}
}

func hkdfExpand32(prk, info []byte) [32]byte {
	var out [32]byte
	r := hkdf.Expand(sha256.New, prk, info)
	if _, err := io.ReadFull(r, out[:]); err != nil {
		panic("cipher: hkdf.Expand failed: " + err.Error())
	}
	return out
}

func hkdf32(ikm, salt, info []byte) [32]byte {
	prk := hkdf.Extract(sha256.New, ikm, salt)
	defer ZeroBytes(prk)
	return hkdfExpand32(prk, info)
}

// UserNonceMasksV4 holds a user's secret 256-entry bit-scatter mask tables for
// Modes 1..3, indexed as [maskIdx][wireMode - 1] (6 KiB total) so all three
// modes for a given maskIdx sit in 24 contiguous bytes during user discovery.
type UserNonceMasksV4 [256][3]uint64

// Mask returns the 64-bit mask for wireMode in {1, 2, 3} at maskIdx, or
// (0, false) if m is nil or wireMode is not a bit-scatter mode.
func (m *UserNonceMasksV4) Mask(wireMode, maskIdx uint8) (uint64, bool) {
	if m == nil || wireMode < WireMode32 || wireMode > WireMode48 {
		return 0, false
	}
	return m[maskIdx][wireMode-1], true
}

// Zero overwrites all mask tables with zero.
func (m *UserNonceMasksV4) Zero() {
	if m == nil {
		return
	}
	for i := range m {
		for j := range m[i] {
			m[i][j] = 0
		}
	}
}

// UserStaticKeysV4 bundles the static subkeys derived from a user's masterKey.
type UserStaticKeysV4 struct {
	UserHintKey    [32]byte
	NonceMaskSeed  [32]byte
	UserNonceMasks UserNonceMasksV4
	EpochBaseKey   [32]byte
}

// Zero overwrites all secret key material in UserStaticKeysV4.
func (k *UserStaticKeysV4) Zero() {
	if k == nil {
		return
	}
	ZeroKey32(&k.UserHintKey)
	ZeroKey32(&k.NonceMaskSeed)
	k.UserNonceMasks.Zero()
	ZeroKey32(&k.EpochBaseKey)
}

// DeriveUserHintKeyV4 derives userHintKey from masterKey.
func DeriveUserHintKeyV4(masterKey [MasterKeySizeV4]byte) [32]byte {
	return hkdf32(masterKey[:], nil, []byte(userHintLabelV4))
}

// DeriveNonceMaskSeedV4 derives nonceMaskSeed from userHintKey.
func DeriveNonceMaskSeedV4(userHintKey [32]byte) [32]byte {
	return hkdf32(userHintKey[:], nil, []byte(nonceMasksLabelV4))
}

// DeriveUserNonceMasksV4 derives a user's secret Modes 1..3 mask tables from nonceMaskSeed.
func DeriveUserNonceMasksV4(nonceMaskSeed [32]byte) UserNonceMasksV4 {
	var masks UserNonceMasksV4
	for mode := WireMode32; mode <= WireMode48; mode++ {
		var nonce [12]byte
		nonce[11] = mode
		table := SampleWeightMasks256(nonceMaskSeed, nonce, 8*WireModeChunkBytesV4(mode))
		col := mode - 1
		for idx := 0; idx < 256; idx++ {
			masks[idx][col] = table[idx]
		}
		for idx := range table {
			table[idx] = 0
		}
	}
	return masks
}

// DeriveEpochBaseKeyV4 derives epochBaseKey from masterKey.
func DeriveEpochBaseKeyV4(masterKey [MasterKeySizeV4]byte) [32]byte {
	return hkdf32(masterKey[:], nil, []byte(epochBaseLabelV4))
}

// DeriveUserStaticKeysV4 derives all static user subkeys and nonce mask tables.
func DeriveUserStaticKeysV4(masterKey [MasterKeySizeV4]byte) UserStaticKeysV4 {
	userHintKey := DeriveUserHintKeyV4(masterKey)
	nonceMaskSeed := DeriveNonceMaskSeedV4(userHintKey)
	return UserStaticKeysV4{
		UserHintKey:    userHintKey,
		NonceMaskSeed:  nonceMaskSeed,
		UserNonceMasks: DeriveUserNonceMasksV4(nonceMaskSeed),
		EpochBaseKey:   DeriveEpochBaseKeyV4(masterKey),
	}
}

// EpochIndexV4 returns the 2-minute epoch index floor(unixSec / 120).
// Negative timestamps clamp to 0.
func EpochIndexV4(unixSec int64) uint64 {
	if unixSec <= 0 {
		return 0
	}
	return uint64(unixSec / EpochDurationSecV4)
}

// DeriveEpochKeyV4 derives the 2-minute handshake epochKey_E for epoch index E.
func DeriveEpochKeyV4(epochBaseKey [32]byte, epoch uint64) [32]byte {
	var salt [8]byte
	binary.BigEndian.PutUint64(salt[:], epoch)
	return hkdf32(epochBaseKey[:], salt[:], []byte(epochLabelV4))
}

// DeriveFlight1KeysV4 derives (hsC2SKey, hsArmorC2SKey) for ClientHello.
func DeriveFlight1KeysV4(epochKey [32]byte, clientWireNonce [24]byte, transportByte, wireMode uint8) (hsC2SKey, hsArmorC2SKey [32]byte) {
	checkTransportByteV4(transportByte)
	if !IsValidWireModeV4(wireMode) {
		panic(fmt.Sprintf("cipher: invalid v4 wireMode %d", wireMode))
	}

	prk := hkdf.Extract(sha256.New, epochKey[:], clientWireNonce[:])
	defer ZeroBytes(prk)

	var info [len(hsC2SLabelV4) + 2]byte
	n := copy(info[:], hsC2SLabelV4)
	info[n] = transportByte
	info[n+1] = wireMode

	var out [64]byte
	defer ZeroBytes(out[:])
	r := hkdf.Expand(sha256.New, prk, info[:])
	if _, err := io.ReadFull(r, out[:]); err != nil {
		panic("cipher: hkdf.Expand failed: " + err.Error())
	}
	copy(hsC2SKey[:], out[:32])
	copy(hsArmorC2SKey[:], out[32:64])
	return hsC2SKey, hsArmorC2SKey
}

// DeriveEarlyDataKeyFromSharedSecretV4 derives the 0-RTT earlyC2SKey from an
// already-computed X25519 shared secret, immediately zeroing intermediate state.
func DeriveEarlyDataKeyFromSharedSecretV4(epochKey, sharedSecret [32]byte, clientWireNonce [24]byte, clientHelloTag [16]byte, transportByte uint8) [32]byte {
	checkTransportByteV4(transportByte)

	var ikm [32 + 24 + 16]byte
	defer ZeroBytes(ikm[:])
	copy(ikm[0:32], sharedSecret[:])
	copy(ikm[32:56], clientWireNonce[:])
	copy(ikm[56:72], clientHelloTag[:])

	earlyPRK := hkdf.Extract(sha256.New, ikm[:], epochKey[:])
	defer ZeroBytes(earlyPRK)

	var info [len(earlyDataLabelV4) + 1]byte
	n := copy(info[:], earlyDataLabelV4)
	info[n] = transportByte

	return hkdfExpand32(earlyPRK, info[:])
}

// DeriveEarlyDataKeyV4 computes X25519 shared secret Z_0 = X25519(localPriv, peerPub),
// rejects low-order points, derives the 0-RTT earlyC2SKey, and immediately zeroes Z_0 and earlyPRK.
func DeriveEarlyDataKeyV4(
	epochKey, localPriv, peerPub [32]byte,
	clientWireNonce [24]byte,
	clientHelloTag [16]byte,
	transportByte uint8,
) ([32]byte, error) {
	checkTransportByteV4(transportByte)

	z0, err := X25519DH(localPriv, peerPub)
	defer ZeroKey32(&z0)
	if err != nil {
		return [32]byte{}, err
	}
	return DeriveEarlyDataKeyFromSharedSecretV4(epochKey, z0, clientWireNonce, clientHelloTag, transportByte), nil
}

// ComputeTCPTranscriptHashV4 computes the 32-byte TCP handshake transcript hash.
func ComputeTCPTranscriptHashV4(
	clientWireNonce [24]byte,
	clientHelloTag [16]byte,
	serverWireNonce [16]byte,
	connID uint64,
	clientEphPub, serverEphPub [32]byte,
) [32]byte {
	var buf [len(thTCPLabelV4) + 24 + 16 + 16 + 8 + 32 + 32]byte
	off := copy(buf[:], thTCPLabelV4)
	off += copy(buf[off:], clientWireNonce[:])
	off += copy(buf[off:], clientHelloTag[:])
	off += copy(buf[off:], serverWireNonce[:])
	binary.BigEndian.PutUint64(buf[off:off+8], connID)
	off += 8
	off += copy(buf[off:], clientEphPub[:])
	copy(buf[off:], serverEphPub[:])
	return sha256.Sum256(buf[:])
}

// ComputeUDPTranscriptHashV4 computes the 32-byte retransmission-invariant UDP
// handshake transcript hash.
func ComputeUDPTranscriptHashV4(
	wireMode, clientHelloFlags uint8,
	connID uint64,
	ticketKeyID uint32,
	clientEphPub, serverEphPub [32]byte,
) [32]byte {
	if !IsValidWireModeV4(wireMode) {
		panic(fmt.Sprintf("cipher: invalid v4 wireMode %d", wireMode))
	}

	var buf [len(thUDPLabelV4) + 48 + 32]byte
	off := copy(buf[:], thUDPLabelV4)
	buf[off] = VersionV4
	buf[off+1] = HandshakeTypeUDPV4
	buf[off+2] = wireMode
	buf[off+3] = clientHelloFlags & 0x01
	off += 4
	binary.BigEndian.PutUint64(buf[off:off+8], connID)
	off += 8
	binary.BigEndian.PutUint32(buf[off:off+4], ticketKeyID)
	off += 4
	off += copy(buf[off:], clientEphPub[:])
	copy(buf[off:], serverEphPub[:])
	return sha256.Sum256(buf[:])
}

// DeriveMasterPRKV4 computes masterPRK = HKDF-Extract(salt=pinnedEpochKey, ikm=sharedSecret).
func DeriveMasterPRKV4(pinnedEpochKey, sharedSecret [32]byte) [32]byte {
	prk := hkdf.Extract(sha256.New, sharedSecret[:], pinnedEpochKey[:])
	defer ZeroBytes(prk)
	var out [32]byte
	copy(out[:], prk)
	return out
}

// DeriveServerHelloPRKV4 derives serverHelloPRK from masterPRK and transcriptHash.
func DeriveServerHelloPRKV4(masterPRK, transcriptHash [32]byte) [32]byte {
	var info [len(shPRKLabelV4) + 32]byte
	off := copy(info[:], shPRKLabelV4)
	copy(info[off:], transcriptHash[:])
	return hkdfExpand32(masterPRK[:], info[:])
}

// DeriveServerHelloHeadPadLenV4 computes the HMAC-derived ServerHello Block A
// prefix padding length serverHeadPadLen (0..255 on TCP, 0..63 on UDP).
func DeriveServerHelloHeadPadLenV4(
	pinnedEpochKey [32]byte,
	transportByte, wireMode uint8,
	connID uint64,
	clientEphPub [32]byte,
	serverWireNonce [16]byte,
) int {
	checkTransportByteV4(transportByte)
	if !IsValidWireModeV4(wireMode) {
		panic(fmt.Sprintf("cipher: invalid v4 wireMode %d", wireMode))
	}

	var msg [len(shNonceLabelV4) + 2 + 8 + 32 + 16]byte
	off := copy(msg[:], shNonceLabelV4)
	msg[off] = transportByte
	msg[off+1] = wireMode
	off += 2
	binary.BigEndian.PutUint64(msg[off:off+8], connID)
	off += 8
	off += copy(msg[off:], clientEphPub[:])
	copy(msg[off:], serverWireNonce[:])

	mac := hmac.New(sha256.New, pinnedEpochKey[:])
	defer mac.Reset()
	mac.Write(msg[:])
	var digest [sha256.Size]byte
	mac.Sum(digest[:0])
	defer ZeroBytes(digest[:])

	if transportByte == TransportUDPV4 {
		return int(digest[0] & 0x3F)
	}
	return int(digest[0])
}

// DeriveServerHelloArmorKeyV4 derives hsArmorS2CKey for one ServerHello transmission.
func DeriveServerHelloArmorKeyV4(pinnedEpochKey [32]byte, transportByte uint8, connID uint64, clientEphPub [32]byte, serverWireNonce [16]byte) [32]byte {
	checkTransportByteV4(transportByte)

	var info [len(shArmorLabelV4) + 1 + 8 + 32]byte
	off := copy(info[:], shArmorLabelV4)
	info[off] = transportByte
	off++
	binary.BigEndian.PutUint64(info[off:off+8], connID)
	off += 8
	copy(info[off:], clientEphPub[:])

	return hkdf32(pinnedEpochKey[:], serverWireNonce[:], info[:])
}

// DeriveServerHelloAEADKeyV4 derives hsS2CKey for one ServerHello transmission.
func DeriveServerHelloAEADKeyV4(serverHelloPRK [32]byte, serverWireNonce [16]byte) [32]byte {
	return hkdf32(serverHelloPRK[:], serverWireNonce[:], []byte(shAEADLabelV4))
}

// MaskServerEphPubV4 XOR-masks (or unmasks) the 32-byte server ephemeral X25519
// public key with ChaCha20(hsArmorS2CKey, nonce=[0x00000002 || uint64_be(0)])[0:32].
func MaskServerEphPubV4(hsArmorS2CKey, serverEphPub [32]byte) [32]byte {
	var nonce [12]byte
	nonce[3] = 0x02
	stream, err := chacha20.NewUnauthenticatedCipher(hsArmorS2CKey[:], nonce[:])
	if err != nil {
		panic("cipher: chacha20 init failed: " + err.Error())
	}
	var out [32]byte
	stream.XORKeyStream(out[:], serverEphPub[:])
	*stream = chacha20.Cipher{}
	return out
}

// SessionKeysV4 holds the directional data-plane, outer-armor, and (on UDP)
// packet-number masking and roaming keys derived from masterPRK and transcriptHash.
type SessionKeysV4 struct {
	AppC2SKey    [32]byte
	AppS2CKey    [32]byte
	ArmorC2SKey  [32]byte
	ArmorS2CKey  [32]byte
	PktNumKeyC2S [32]byte // UDP only (zero on TCP)
	PktNumKeyS2C [32]byte // UDP only (zero on TCP)
	RoamKey      [32]byte // UDP only (zero on TCP)
}

// Zero overwrites all keys in SessionKeysV4 with zero.
func (k *SessionKeysV4) Zero() {
	if k == nil {
		return
	}
	ZeroKey32(&k.AppC2SKey)
	ZeroKey32(&k.AppS2CKey)
	ZeroKey32(&k.ArmorC2SKey)
	ZeroKey32(&k.ArmorS2CKey)
	ZeroKey32(&k.PktNumKeyC2S)
	ZeroKey32(&k.PktNumKeyS2C)
	ZeroKey32(&k.RoamKey)
}

func expandWithTranscriptV4(masterPRK, transcriptHash [32]byte, label string) [32]byte {
	var info [64]byte
	off := copy(info[:], label)
	off += copy(info[off:], transcriptHash[:])
	return hkdfExpand32(masterPRK[:], info[:off])
}

// DeriveSessionKeysV4 derives directional data-plane and (for UDP) packet-number
// masking and roaming keys from masterPRK and transcriptHash.
func DeriveSessionKeysV4(masterPRK, transcriptHash [32]byte, transportByte uint8) SessionKeysV4 {
	checkTransportByteV4(transportByte)

	keys := SessionKeysV4{
		AppC2SKey:   expandWithTranscriptV4(masterPRK, transcriptHash, appC2SLabelV4),
		AppS2CKey:   expandWithTranscriptV4(masterPRK, transcriptHash, appS2CLabelV4),
		ArmorC2SKey: expandWithTranscriptV4(masterPRK, transcriptHash, armorC2SLabelV4),
		ArmorS2CKey: expandWithTranscriptV4(masterPRK, transcriptHash, armorS2CLabelV4),
	}
	if transportByte == TransportUDPV4 {
		keys.PktNumKeyC2S = expandWithTranscriptV4(masterPRK, transcriptHash, hpC2SLabelV4)
		keys.PktNumKeyS2C = expandWithTranscriptV4(masterPRK, transcriptHash, hpS2CLabelV4)
		keys.RoamKey = expandWithTranscriptV4(masterPRK, transcriptHash, roamLabelV4)
	}
	return keys
}

// DeriveHandshakeKeysV4 computes ephemeral X25519 DH, derives masterPRK,
// serverHelloPRK, and directional SessionKeysV4, and immediately zeroes Z and masterPRK.
func DeriveHandshakeKeysV4(pinnedEpochKey, localPriv, peerPub, transcriptHash [32]byte, transportByte uint8) (serverHelloPRK [32]byte, keys SessionKeysV4, err error) {
	checkTransportByteV4(transportByte)

	shared, err := X25519DH(localPriv, peerPub)
	defer ZeroKey32(&shared)
	if err != nil {
		return [32]byte{}, SessionKeysV4{}, err
	}

	masterPRK := DeriveMasterPRKV4(pinnedEpochKey, shared)
	defer ZeroKey32(&masterPRK)

	serverHelloPRK = DeriveServerHelloPRKV4(masterPRK, transcriptHash)
	keys = DeriveSessionKeysV4(masterPRK, transcriptHash, transportByte)
	return serverHelloPRK, keys, nil
}

// RatchetTCPKeysV4 performs the deterministic TCP 2^24-segment directional key ratchet.
func RatchetTCPKeysV4(appKey, armorKey [32]byte) (nextAppKey, nextArmorKey [32]byte) {
	nextAppKey = hkdf32(appKey[:], nil, []byte(rekeyLabelV4))
	nextArmorKey = hkdf32(armorKey[:], nil, []byte(rekeyLabelV4))
	return nextAppKey, nextArmorKey
}

// DeriveASCIILineKeyV4 derives the Mode-5 CRLF linePRG key from initArmorKey
// and the 16-byte outer wire prefix.
func DeriveASCIILineKeyV4(initArmorKey [32]byte, outerPrefix [16]byte) [32]byte {
	mac := hmac.New(sha256.New, initArmorKey[:])
	defer mac.Reset()
	mac.Write([]byte(asciiLinesLabelV4))
	mac.Write(outerPrefix[:])
	var out [32]byte
	mac.Sum(out[:0])
	return out
}

// RatchetASCIILineKeyV4 advances a Mode-5 TCP direction's CRLF linePRG key at
// the segSeq == 2^24 - 1 ratchet boundary.
func RatchetASCIILineKeyV4(nextArmorKey, prevLineKey [32]byte) [32]byte {
	mac := hmac.New(sha256.New, nextArmorKey[:])
	defer mac.Reset()
	mac.Write([]byte(asciiRekeyLabelV4))
	mac.Write(prevLineKey[:])
	var out [32]byte
	mac.Sum(out[:0])
	return out
}

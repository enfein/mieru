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

package serveruser

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync/atomic"

	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/cipher"
	"github.com/enfein/mieru/v3/pkg/log"
)

// metadataLength is the fixed plaintext size of mieru protocol metadata.
// We don't use the definition in protocol package, because protocol depends on
// this package.
const metadataLength = 32

// user is the immutable v3 authentication record used by server side user discovery.
// IDs are dense within one generation and start at 1. ID 0 is reserved for an
// empty source-user cache slot.
type user struct {
	id         uint32
	name       string
	credential [sha256.Size]byte
	decryptor  *cipher.StatelessDecryptor
	policy     Policy
}

// state is immutable after publication, except for its explicitly
// concurrent cache. A cache belongs to exactly one state generation.
type state struct {
	users []user
	cache *sourceUserCache
}

// discoveryResult contains only the matched identity and immutable
// policy needed after discovery. generation is retained only while the caller
// validates and commits initial authentication; established connections and
// sessions must not retain it.
type discoveryResult struct {
	block             cipher.BlockCipher
	decryptedMetadata []byte
	userID            uint32
	userContext       cipher.BlockContext
	policy            Policy
	origin            matchOrigin
	generation        *state
	attempts          int
}

func (r discoveryResult) authentication(source Source) Authentication {
	var cache *sourceUserCache
	if r.generation != nil {
		cache = r.generation.cache
	}
	return Authentication{
		userID: r.userID,
		policy: r.policy,
		origin: r.origin,
		cache:  cache,
		source: source,
	}
}

// SetUsersV3 compiles and atomically publishes a new protocol v3 server user generation.
func (r *Registry) SetUsersV3(users map[string]*appctlpb.User) {
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()

	next := buildState(users, &r.stats)
	old := r.users.Swap(next)
	r.protocolVersion.Store(int32(appctlpb.ProtocolVersion_PROTOCOL_VERSION_3))
	if old != nil {
		old.cache.retire()
	}
	if oldV4 := r.usersV4.Swap(nil); oldV4 != nil {
		oldV4.cache.retire()
	}
}

// HasUsersV3 reports whether the current v3 generation contains a usable user.
func (r *Registry) HasUsersV3() bool {
	st := r.users.Load()
	return st != nil && len(st.users) != 0
}

// Discover decrypts v3 metadata with the current user registry. When
// requireCurrent is true, discovery retries if users are reloaded before the
// result is returned.
func (r *Registry) Discover(encryptedMetadata []byte, source Source, requireCurrent bool) (cipher.BlockCipher, []byte, Authentication, error) {
	result, err := discoverUser(&r.users, encryptedMetadata, source, requireCurrent, nil)
	if err != nil {
		return nil, nil, Authentication{}, err
	}
	result.block.SetBlockContext(result.userContext)
	return result.block, result.decryptedMetadata, result.authentication(source), nil
}

func buildState(users map[string]*appctlpb.User, stats *sourceUserCacheStats) *state {
	inputs := prepareUserInputs(users)
	compiled := make([]user, 0, len(inputs))
	for _, input := range inputs {
		credential, err := buildCredential(input.user, input.name)
		if err != nil {
			log.Warnf("Skipping server user %q: %v", input.name, err)
			continue
		}
		decryptor, err := cipher.NewStatelessDecryptor(credential[:])
		if err != nil {
			log.Warnf("Skipping server user %q: failed to prepare credential", input.name)
			continue
		}
		compiled = append(compiled, user{
			id:         uint32(len(compiled) + 1),
			name:       input.name,
			credential: credential,
			decryptor:  decryptor,
			policy:     buildPolicy(input.user),
		})
	}

	return &state{
		users: compiled,
		cache: newSourceUserCache(stats),
	}
}

func buildCredential(user *appctlpb.User, name string) ([sha256.Size]byte, error) {
	var credential [sha256.Size]byte
	if user == nil {
		return credential, fmt.Errorf("user record is nil")
	}
	if user.GetHashedPassword() != "" {
		decoded, err := hex.DecodeString(user.GetHashedPassword())
		if err != nil {
			return credential, fmt.Errorf("hashed credential is not valid hexadecimal")
		}
		if len(decoded) != len(credential) {
			return credential, fmt.Errorf("hashed credential decodes to %d bytes, want %d", len(decoded), len(credential))
		}
		copy(credential[:], decoded)
		return credential, nil
	}
	if user.GetPassword() == "" {
		return credential, fmt.Errorf("credential is empty")
	}
	copy(credential[:], cipher.HashPassword([]byte(user.GetPassword()), []byte(name)))
	return credential, nil
}

// discoverUser tries one immutable state generation. When requireCurrent
// is true, a concurrent publication forces the complete discovery to retry
// before the result can be installed.
func discoverUser(
	publisher *atomic.Pointer[state],
	encryptedMetadata []byte,
	source Source,
	requireCurrent bool,
	afterAttempt func(*state),
) (discoveryResult, error) {
	if len(encryptedMetadata) < cipher.DefaultNonceSize {
		return discoveryResult{}, fmt.Errorf("encrypted metadata is shorter than nonce")
	}
	if publisher == nil {
		return discoveryResult{}, fmt.Errorf("server user publisher is nil")
	}

	for {
		st := publisher.Load()
		if st == nil || len(st.users) == 0 {
			return discoveryResult{}, fmt.Errorf("no server user found")
		}

		result := tryState(st, encryptedMetadata, source)
		if afterAttempt != nil {
			afterAttempt(st)
		}
		if requireCurrent && publisher.Load() != st {
			continue
		}
		if result.block == nil {
			return discoveryResult{}, fmt.Errorf("cipher.TryDecrypt() failed for all users")
		}
		if st.cache != nil && st.cache.stats != nil && result.origin == matchCachedHint {
			st.cache.stats.authenticationHits.Add(1)
		}
		result.generation = st
		return result, nil
	}
}

// tryState applies the identity-preserving candidate order:
// cached hint matches, then remaining registry hint matches. Each user is
// tried at most once even when it appears in both phases.
func tryState(st *state, encryptedMeta []byte, source Source) discoveryResult {
	nonce := encryptedMeta[:cipher.DefaultNonceSize]
	var trialPlaintext [metadataLength]byte
	var cachedIDs [sourceUserCacheUsers]uint32
	cachedCount := 0
	if source.valid && st.cache != nil {
		cachedIDs, cachedCount = st.cache.lookup(source.key)
	}

	var attemptedCachedIDs [sourceUserCacheUsers]uint32
	attemptedCachedCount := 0
	attempts := 0

	// A successful cached hint match is the normal warm path and returns
	// without scanning the complete registry.
	for i := 0; i < cachedCount; i++ {
		u := userByID(st, cachedIDs[i])
		if u == nil || userIDWasAttempted(&attemptedCachedIDs, attemptedCachedCount, u.id) || !cipher.CheckUserFromHint([]byte(u.name), nonce) {
			continue
		}
		attemptedCachedCount = markUserIDAttempted(&attemptedCachedIDs, attemptedCachedCount, u.id)
		attempts++
		if result := tryUser(u, encryptedMeta, trialPlaintext[:0], matchCachedHint); result.block != nil {
			result.attempts = attempts
			return result
		}
	}

	// No cached user matched the hint and authenticated. Scan the remaining
	// registry users whose names match the hint.
	if st.cache != nil && st.cache.stats != nil {
		st.cache.stats.fullFallbacks.Add(1)
	}
	for i := range st.users {
		u := &st.users[i]
		if userIDWasAttempted(&attemptedCachedIDs, attemptedCachedCount, u.id) || !cipher.CheckUserFromHint([]byte(u.name), nonce) {
			continue
		}
		attempts++
		if result := tryUser(u, encryptedMeta, trialPlaintext[:0], matchRegistryHint); result.block != nil {
			result.attempts = attempts
			return result
		}
	}

	return discoveryResult{attempts: attempts}
}

func userByID(st *state, userID uint32) *user {
	if st == nil || userID == 0 || userID > uint32(len(st.users)) {
		return nil
	}
	u := &st.users[userID-1]
	if u.id != userID {
		return nil
	}
	return u
}

func tryUser(u *user, encryptedMeta, dst []byte, origin matchOrigin) discoveryResult {
	cipher.ServerHintMatchDecrypt.Add(1)
	block, plaintext, err := u.decryptor.TryDecrypt(encryptedMeta, dst)
	if err != nil {
		cipher.ServerFailedHintMatchDecrypt.Add(1)
		return discoveryResult{}
	}
	return discoveryResult{
		block:             block,
		decryptedMetadata: plaintext,
		userID:            u.id,
		userContext:       cipher.BlockContext{UserName: u.name},
		policy:            u.policy,
		origin:            origin,
	}
}

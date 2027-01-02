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
	"crypto/subtle"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/cipher"
	"github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/log"
)

const (
	// DefaultHandshakeRatePerSecV4 is the sustained per-user protocol v4 handshake rate limit.
	DefaultHandshakeRatePerSecV4 = 100

	// DefaultHandshakeBurstV4 is the per-user protocol v4 handshake burst capacity.
	DefaultHandshakeBurstV4 = 250

	handshakeTokenUnitV4        int64 = int64(time.Second)
	handshakeMaxTokensV4        int64 = DefaultHandshakeBurstV4 * handshakeTokenUnitV4
	handshakeMaxRefillElapsedNs int64 = (handshakeMaxTokensV4 / DefaultHandshakeRatePerSecV4) + int64(time.Second)
)

// EpochKeysV4 holds a user's candidate 2-minute handshake epoch keys ordered as
// [E_now, E_now-1, E_now+1] (or [0, 1] when E_now == 0).
type EpochKeysV4 struct {
	Epochs [3]uint64
	Keys   [3][32]byte
	Count  int
}

type epochSnapshotV4 struct {
	center uint64
	keys   EpochKeysV4
}

// epochKeyCacheV4 caches a user's [E_now, E_now-1, E_now+1] epoch keys with a
// lock-free, allocation-free fast path.
type epochKeyCacheV4 struct {
	snap atomic.Pointer[epochSnapshotV4]
	mu   sync.Mutex
}

func (c *epochKeyCacheV4) get(epochBaseKey [32]byte, epochNow uint64) EpochKeysV4 {
	if s := c.snap.Load(); s != nil && s.center == epochNow {
		return s.keys
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	prev := c.snap.Load()
	if prev != nil && prev.center == epochNow {
		return prev.keys
	}

	deriveOrReuse := func(epoch uint64) [32]byte {
		if prev != nil {
			for i := 0; i < prev.keys.Count; i++ {
				if prev.keys.Epochs[i] == epoch {
					return prev.keys.Keys[i]
				}
			}
		}
		return cipher.DeriveEpochKeyV4(epochBaseKey, epoch)
	}

	next := &epochSnapshotV4{center: epochNow}
	if epochNow == 0 {
		next.keys.Count = 2
		next.keys.Epochs[0] = 0
		next.keys.Keys[0] = deriveOrReuse(0)
		next.keys.Epochs[1] = 1
		next.keys.Keys[1] = deriveOrReuse(1)
	} else {
		next.keys.Count = 3
		next.keys.Epochs[0] = epochNow
		next.keys.Keys[0] = deriveOrReuse(epochNow)
		next.keys.Epochs[1] = epochNow - 1
		next.keys.Keys[1] = deriveOrReuse(epochNow - 1)
		next.keys.Epochs[2] = epochNow + 1
		next.keys.Keys[2] = deriveOrReuse(epochNow + 1)
	}
	c.snap.Store(next)
	return next.keys
}

// handshakeLimiterV4 implements a per-user token bucket (100/s, burst 250)
// using exact nanosecond-scaled integer arithmetic.
type handshakeLimiterV4 struct {
	mu          sync.Mutex
	tokens      int64
	lastRefill  time.Time
	initialized bool
}

func (l *handshakeLimiterV4) allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.initialized {
		l.initialized = true
		l.lastRefill = now
		l.tokens = handshakeMaxTokensV4
	} else {
		elapsed := int64(now.Sub(l.lastRefill))
		if elapsed > 0 {
			if elapsed > handshakeMaxRefillElapsedNs {
				l.tokens = handshakeMaxTokensV4
			} else {
				l.tokens += elapsed * DefaultHandshakeRatePerSecV4
				if l.tokens > handshakeMaxTokensV4 {
					l.tokens = handshakeMaxTokensV4
				}
			}
			l.lastRefill = now
		}
	}

	if l.tokens < handshakeTokenUnitV4 {
		return false
	}
	l.tokens -= handshakeTokenUnitV4
	return true
}

// userV4 holds one compiled protocol v4 server user.
// IDs are dense within one generation and start at 1 (0 is reserved for empty
// sourceUserCache slots).
type userV4 struct {
	id                uint32
	name              string
	policy            Policy
	masterKey         [cipher.MasterKeySizeV4]byte
	rawPwHash         [sha256.Size]byte
	hasRawFingerprint bool
	epochBaseKey      [32]byte
	epochCache        epochKeyCacheV4
	hsLimiter         handshakeLimiterV4
}

// stateV4 is one immutable protocol v4 user generation (except for its
// explicitly concurrent sourceUserCache, per-user epochKeyCacheV4, and
// per-user handshakeLimiterV4).
//
// hintMidstates (64-byte strided) and nonceMasks (8-byte strided) are stored
// in parallel slices aligned with users so cold-handshake scans stay in L1/L2
// cache without touching []userV4 on non-matching users.
type stateV4 struct {
	hintMidstates []cipher.HintMidstate
	nonceMasks    []*cipher.UserNonceMasksV4
	users         []userV4
	byName        map[string]int
	cache         *sourceUserCache
	clock         *atomic.Pointer[common.Clock]
}

func (s *stateV4) now() time.Time {
	if s != nil && s.clock != nil {
		if clk := s.clock.Load(); clk != nil {
			return clk.Now()
		}
	}
	return time.Now()
}

// CandidateV4 represents one (user, WireMode, HeadPadLen) match yielded during
// v4 clientWireNonce discovery.
type CandidateV4 struct {
	UserID     uint32
	WireMode   uint8
	HeadPadLen uint8
	FromCache  bool

	user  *userV4
	state *stateV4
}

// Policy returns the immutable policy snapshot for the candidate user.
func (c CandidateV4) Policy() Policy {
	if c.user == nil {
		return Policy{}
	}
	return c.user.policy
}

// EpochKeys returns the candidate user's [E_now, E_now-1, E_now+1] epoch keys
// for serverNowSec using the per-user lock-free 3-epoch cache.
func (c CandidateV4) EpochKeys(serverNowSec int64) EpochKeysV4 {
	if c.user == nil {
		return EpochKeysV4{}
	}
	return c.user.epochCache.get(c.user.epochBaseKey, cipher.EpochIndexV4(serverNowSec))
}

// AllowHandshake consumes one token from the candidate user's per-user
// handshake rate limiter (100/s, burst 250) at the registry clock's current time.
// Callers must invoke this only after Block A AEAD and timestamp checks pass.
func (c CandidateV4) AllowHandshake() bool {
	if c.user == nil {
		return false
	}
	return c.user.hsLimiter.allow(c.state.now())
}

// AllowHandshakeAt consumes one token from the candidate user's per-user
// handshake rate limiter at the supplied timestamp now.
func (c CandidateV4) AllowHandshakeAt(now time.Time) bool {
	if c.user == nil {
		return false
	}
	return c.user.hsLimiter.allow(now)
}

// Authentication returns a pending Authentication value that records
// (source, UserID) into the discovery generation's sourceUserCache when
// Record() is invoked after full Flight-1 Block A and Block B verification.
func (c CandidateV4) Authentication(source Source) Authentication {
	if c.user == nil || c.state == nil {
		return Authentication{}
	}
	origin := matchRegistryHint
	if c.FromCache {
		origin = matchCachedHint
	}
	return Authentication{
		userID: c.UserID,
		policy: c.user.policy,
		origin: origin,
		cache:  c.state.cache,
		source: source,
	}
}

// SetUsersV4 compiles and atomically publishes a new protocol v4 server user
// generation. Pre-hashed User.hashedPasswordV4 entries load without bcrypt,
// raw-password bcrypt derivations run in parallel across GOMAXPROCS workers,
// and unchanged credentials from the previous generation reuse their compiled
// key material.
func (r *Registry) SetUsersV4(users map[string]*appctlpb.User) {
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()

	prev := r.usersV4.Load()
	deriveFn := r.deriveMasterKeyV4
	if deriveFn == nil {
		deriveFn = cipher.DeriveMasterKeyV4
	}
	next := buildStateV4(users, prev, &r.stats, &r.clock, deriveFn)
	old := r.usersV4.Swap(next)
	r.protocolVersion.Store(int32(appctlpb.ProtocolVersion_PROTOCOL_VERSION_4))
	if old != nil {
		old.cache.retire()
	}
	if oldV3 := r.users.Swap(nil); oldV3 != nil {
		oldV3.cache.retire()
	}
}

// HasUsersV4 reports whether the current protocol v4 generation contains a usable user.
func (r *Registry) HasUsersV4() bool {
	st := r.usersV4.Load()
	return st != nil && len(st.users) != 0
}

// DiscoverV4 discovers a protocol v4 user matching probe. When source is valid,
// it checks cached users in sourceUserCache first in MRU order; if source misses
// or no cached candidate is accepted by accept, it mandatorily falls through
// to scanning the full contiguous []cipher.HintMidstate slice (skipping cached
// users already checked).
func (r *Registry) DiscoverV4(
	probe *cipher.ClientWireNonceProbe,
	source Source,
	accept func(CandidateV4) bool,
) (CandidateV4, Authentication, bool) {
	if probe == nil || accept == nil || !probe.AnyFeasible() {
		return CandidateV4{}, Authentication{}, false
	}
	st := r.usersV4.Load()
	if st == nil || len(st.users) == 0 {
		return CandidateV4{}, Authentication{}, false
	}

	var attemptedCachedIDs [sourceUserCacheUsers]uint32
	attemptedCachedCount := 0
	if source.valid && st.cache != nil {
		cand, matched, attemptedCount := scanCachedV4(st, probe, source, &attemptedCachedIDs, accept)
		attemptedCachedCount = attemptedCount
		if matched {
			if st.cache.stats != nil {
				st.cache.stats.authenticationHits.Add(1)
			}
			return cand, cand.Authentication(source), true
		}
	}

	if st.cache != nil && st.cache.stats != nil {
		st.cache.stats.fullFallbacks.Add(1)
	}
	if cand, matched := scanAllV4(st, probe, &attemptedCachedIDs, attemptedCachedCount, accept); matched {
		return cand, cand.Authentication(source), true
	}
	return CandidateV4{}, Authentication{}, false
}

// DiscoverCachedV4 checks only the sourceUserCache candidates for source.
// If source misses or no cached candidate is accepted,
// it returns false and the caller must fall through to DiscoverFullV4 so
// co-tenants behind a shared NAT IP never lock each other out.
func (r *Registry) DiscoverCachedV4(
	probe *cipher.ClientWireNonceProbe,
	source Source,
	accept func(CandidateV4) bool,
) (CandidateV4, Authentication, bool) {
	if !source.valid || probe == nil || accept == nil || !probe.AnyFeasible() {
		return CandidateV4{}, Authentication{}, false
	}
	st := r.usersV4.Load()
	if st == nil || len(st.users) == 0 || st.cache == nil {
		return CandidateV4{}, Authentication{}, false
	}

	var attemptedCachedIDs [sourceUserCacheUsers]uint32
	cand, matched, _ := scanCachedV4(st, probe, source, &attemptedCachedIDs, accept)
	if !matched {
		return CandidateV4{}, Authentication{}, false
	}
	if st.cache.stats != nil {
		st.cache.stats.authenticationHits.Add(1)
	}
	return cand, cand.Authentication(source), true
}

// DiscoverFullV4 scans the full contiguous []cipher.HintMidstate slice across
// all registered v4 users. The returned Authentication carries source so
// auth.Record() populates sourceUserCache upon full Flight-1 authentication.
func (r *Registry) DiscoverFullV4(
	probe *cipher.ClientWireNonceProbe,
	source Source,
	accept func(CandidateV4) bool,
) (CandidateV4, Authentication, bool) {
	if probe == nil || accept == nil || !probe.AnyFeasible() {
		return CandidateV4{}, Authentication{}, false
	}
	st := r.usersV4.Load()
	if st == nil || len(st.users) == 0 {
		return CandidateV4{}, Authentication{}, false
	}

	if st.cache != nil && st.cache.stats != nil {
		st.cache.stats.fullFallbacks.Add(1)
	}
	var noSkip [sourceUserCacheUsers]uint32
	if cand, matched := scanAllV4(st, probe, &noSkip, 0, accept); matched {
		return cand, cand.Authentication(source), true
	}
	return CandidateV4{}, Authentication{}, false
}

func scanCachedV4(
	st *stateV4,
	probe *cipher.ClientWireNonceProbe,
	source Source,
	attempted *[sourceUserCacheUsers]uint32,
	accept func(CandidateV4) bool,
) (CandidateV4, bool, int) {
	cachedIDs, cachedCount := st.cache.lookup(source.key)
	attemptedCount := 0
	var matches [5]cipher.ClientWireNonceMatch

	for i := 0; i < cachedCount; i++ {
		uid := cachedIDs[i]
		if uid == 0 || uid > uint32(len(st.users)) {
			continue
		}
		idx := uid - 1
		u := &st.users[idx]
		if u.id != uid || userIDWasAttempted(attempted, attemptedCount, uid) {
			continue
		}
		attemptedCount = markUserIDAttempted(attempted, attemptedCount, uid)

		n := probe.MatchCandidate(&st.hintMidstates[idx], st.nonceMasks[idx], &matches)
		for m := 0; m < n; m++ {
			cand := CandidateV4{
				UserID:     uid,
				WireMode:   matches[m].WireMode,
				HeadPadLen: matches[m].HeadPadLen,
				FromCache:  true,
				user:       u,
				state:      st,
			}
			if accept(cand) {
				return cand, true, attemptedCount
			}
		}
	}
	return CandidateV4{}, false, attemptedCount
}

func scanAllV4(
	st *stateV4,
	probe *cipher.ClientWireNonceProbe,
	skipIDs *[sourceUserCacheUsers]uint32,
	skipCount int,
	accept func(CandidateV4) bool,
) (CandidateV4, bool) {
	midstates := st.hintMidstates
	masks := st.nonceMasks
	users := st.users
	if len(midstates) == 0 {
		return CandidateV4{}, false
	}
	_ = masks[len(midstates)-1]
	var matches [5]cipher.ClientWireNonceMatch

	for i := range midstates {
		uid := uint32(i + 1)
		if skipCount > 0 && userIDWasAttempted(skipIDs, skipCount, uid) {
			continue
		}
		n := probe.MatchCandidate(&midstates[i], masks[i], &matches)
		if n == 0 {
			continue
		}
		u := &users[i]
		for m := 0; m < n; m++ {
			cand := CandidateV4{
				UserID:     uid,
				WireMode:   matches[m].WireMode,
				HeadPadLen: matches[m].HeadPadLen,
				FromCache:  false,
				user:       u,
				state:      st,
			}
			if accept(cand) {
				return cand, true
			}
		}
	}
	return CandidateV4{}, false
}

type compileSlotV4 struct {
	name              string
	policy            Policy
	masterKey         [cipher.MasterKeySizeV4]byte
	rawPwHash         [sha256.Size]byte
	hasRawFingerprint bool
	hintMidstate      cipher.HintMidstate
	nonceMasks        *cipher.UserNonceMasksV4
	epochBaseKey      [32]byte
}

func (s *compileSlotV4) zeroTemp() {
	cipher.ZeroKey32(&s.masterKey)
	cipher.ZeroKey32(&s.rawPwHash)
	s.hintMidstate.Zero()
	cipher.ZeroKey32(&s.epochBaseKey)
}

type deriveJobV4 struct {
	slotIdx     int
	needsBcrypt bool
	password    string
	rawPwHash   [sha256.Size]byte
	masterKey   [cipher.MasterKeySizeV4]byte
}

func buildStateV4(
	users map[string]*appctlpb.User,
	prev *stateV4,
	stats *sourceUserCacheStats,
	clock *atomic.Pointer[common.Clock],
	deriveMasterKey func(username, password []byte) [cipher.MasterKeySizeV4]byte,
) *stateV4 {
	inputs := prepareUserInputs(users)
	slots := make([]compileSlotV4, 0, len(inputs))
	pending := make([]deriveJobV4, 0, len(inputs))

	for _, input := range inputs {
		if input.user == nil {
			log.Warnf("Skipping server user %q: user record is nil", input.name)
			continue
		}

		var prevUser *userV4
		var prevMidstate *cipher.HintMidstate
		var prevNonceMasks *cipher.UserNonceMasksV4
		if prev != nil {
			if prevIdx, ok := prev.byName[input.name]; ok {
				prevUser = &prev.users[prevIdx]
				prevMidstate = &prev.hintMidstates[prevIdx]
				prevNonceMasks = prev.nonceMasks[prevIdx]
			}
		}

		if hashedV4 := input.user.GetHashedPasswordV4(); hashedV4 != "" {
			mk, err := cipher.ParseHashedPasswordV4(hashedV4)
			if err != nil {
				log.Warnf("Skipping server user %q: %v", input.name, err)
				continue
			}
			slotIdx := len(slots)
			slots = append(slots, compileSlotV4{
				name:   input.name,
				policy: buildPolicy(input.user),
			})
			if prevUser != nil && subtle.ConstantTimeCompare(prevUser.masterKey[:], mk[:]) == 1 {
				slots[slotIdx].masterKey = prevUser.masterKey
				slots[slotIdx].hintMidstate = *prevMidstate
				slots[slotIdx].nonceMasks = prevNonceMasks
				slots[slotIdx].epochBaseKey = prevUser.epochBaseKey
			} else {
				pending = append(pending, deriveJobV4{
					slotIdx:     slotIdx,
					needsBcrypt: false,
					masterKey:   mk,
				})
			}
			cipher.ZeroKey32(&mk)
			continue
		}

		rawPassword := input.user.GetPassword()
		if rawPassword == "" {
			log.Warnf("Skipping server user %q: v4 credential is empty", input.name)
			continue
		}

		pwHash := sha256.Sum256([]byte(rawPassword))
		slotIdx := len(slots)
		slots = append(slots, compileSlotV4{
			name:   input.name,
			policy: buildPolicy(input.user),
		})
		if prevUser != nil && prevUser.hasRawFingerprint && subtle.ConstantTimeCompare(prevUser.rawPwHash[:], pwHash[:]) == 1 {
			slots[slotIdx].masterKey = prevUser.masterKey
			slots[slotIdx].rawPwHash = prevUser.rawPwHash
			slots[slotIdx].hasRawFingerprint = true
			slots[slotIdx].hintMidstate = *prevMidstate
			slots[slotIdx].nonceMasks = prevNonceMasks
			slots[slotIdx].epochBaseKey = prevUser.epochBaseKey
		} else {
			pending = append(pending, deriveJobV4{
				slotIdx:     slotIdx,
				needsBcrypt: true,
				password:    rawPassword,
				rawPwHash:   pwHash,
			})
		}
		cipher.ZeroKey32(&pwHash)
	}

	if len(pending) > 0 {
		workers := runtime.GOMAXPROCS(0)
		if workers < 1 {
			workers = 1
		}
		if workers > len(pending) {
			workers = len(pending)
		}

		runJob := func(jobIdx int) {
			job := &pending[jobIdx]
			slot := &slots[job.slotIdx]
			mk := job.masterKey
			if job.needsBcrypt {
				mk = deriveMasterKey([]byte(slot.name), []byte(job.password))
				slot.rawPwHash = job.rawPwHash
				slot.hasRawFingerprint = true
			}
			staticKeys := cipher.DeriveUserStaticKeysV4(mk)
			masks := new(cipher.UserNonceMasksV4)
			*masks = staticKeys.UserNonceMasks

			slot.masterKey = mk
			slot.hintMidstate = cipher.NewHintMidstate(staticKeys.UserHintKey)
			slot.nonceMasks = masks
			slot.epochBaseKey = staticKeys.EpochBaseKey

			staticKeys.Zero()
			cipher.ZeroKey32(&mk)
			cipher.ZeroKey32(&job.masterKey)
			cipher.ZeroKey32(&job.rawPwHash)
		}

		if workers == 1 {
			for i := range pending {
				runJob(i)
			}
		} else {
			var nextIdx atomic.Int64
			var wg sync.WaitGroup
			wg.Add(workers)
			for w := 0; w < workers; w++ {
				go func() {
					defer wg.Done()
					for {
						idx := int(nextIdx.Add(1) - 1)
						if idx >= len(pending) {
							return
						}
						runJob(idx)
					}
				}()
			}
			wg.Wait()
		}
	}

	compiled := make([]userV4, len(slots))
	midstates := make([]cipher.HintMidstate, len(slots))
	nonceMasks := make([]*cipher.UserNonceMasksV4, len(slots))
	byName := make(map[string]int, len(slots))
	for i := range slots {
		slot := &slots[i]
		compiled[i] = userV4{
			id:                uint32(i + 1),
			name:              slot.name,
			policy:            slot.policy,
			masterKey:         slot.masterKey,
			rawPwHash:         slot.rawPwHash,
			hasRawFingerprint: slot.hasRawFingerprint,
			epochBaseKey:      slot.epochBaseKey,
		}
		midstates[i] = slot.hintMidstate
		nonceMasks[i] = slot.nonceMasks
		byName[slot.name] = i
		slot.zeroTemp()
	}

	return &stateV4{
		hintMidstates: midstates,
		nonceMasks:    nonceMasks,
		users:         compiled,
		byName:        byName,
		cache:         newSourceUserCache(stats),
		clock:         clock,
	}
}

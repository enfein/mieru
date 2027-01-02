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
	"sort"
	"sync"
	"sync/atomic"

	"github.com/enfein/mieru/v3/apis/constant"
	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/cipher"
	"github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/log"
)

// Policy contains the value-based user settings retained after
// authentication.
type Policy struct {
	name            string
	quotas          []Quota
	allowPrivateIP  bool
	allowLoopbackIP bool
}

// Quota is one traffic allowance in a server user policy.
type Quota struct {
	days      int32
	megabytes int32
}

// Name returns the authenticated user name.
func (p Policy) Name() string { return p.name }

// Quotas returns the immutable traffic allowances in this policy.
func (p Policy) Quotas() []Quota { return p.quotas }

// AllowPrivateIP reports whether the user is allowed to connect to private IP destinations.
func (p Policy) AllowPrivateIP() bool { return p.allowPrivateIP }

// AllowLoopbackIP reports whether the user is allowed to connect to loopback IP destinations.
func (p Policy) AllowLoopbackIP() bool { return p.allowLoopbackIP }

// Days returns the quota lookback period in days.
func (q Quota) Days() int32 { return q.days }

// Megabytes returns the quota allowance in megabytes.
func (q Quota) Megabytes() int32 { return q.megabytes }

// Registry owns the current server users and their source decryption cache.
// Its zero value is ready to use and defaults to protocol version 3.
type Registry struct {
	protocolVersion atomic.Int32
	clock           atomic.Pointer[common.Clock]
	reloadMu        sync.Mutex
	users           atomic.Pointer[state]
	usersV4         atomic.Pointer[stateV4]
	stats           sourceUserCacheStats

	// deriveMasterKeyV4 overrides cipher.DeriveMasterKeyV4 in tests.
	deriveMasterKeyV4 func(username, password []byte) [cipher.MasterKeySizeV4]byte
}

// Source identifies an optional source-user cache lookup.
// A zero value disables the cache without changing registry discovery.
type Source struct {
	key   [16]byte
	valid bool
}

type matchOrigin uint8

const (
	matchUnknown matchOrigin = iota
	matchCachedHint
	matchRegistryHint
)

// Authentication is retained only while a newly authenticated
// segment or handshake is structurally validated and dispatched.
// In particular, its cache reference must not be retained by an
// established underlay or session after Record() is invoked.
type Authentication struct {
	userID uint32
	policy Policy
	origin matchOrigin
	cache  *sourceUserCache
	source Source
}

func (a *Authentication) valid() bool {
	return a != nil && a.userID != 0 && a.cache != nil
}

// Valid reports whether this value holds a pending authentication.
func (a *Authentication) Valid() bool { return a.valid() }

// UserID returns the generation-local numeric identifier of the authenticated user.
func (a Authentication) UserID() uint32 { return a.userID }

// Policy returns the immutable policy of the authenticated user.
func (a Authentication) Policy() Policy { return a.policy }

// recordAuthenticated records only into the generation used for discovery.
// A concurrent reload may already have retired that generation's cache, in
// which case the update is intentionally a no-op.
func (a *Authentication) recordAuthenticated() {
	if !a.valid() {
		return
	}
	cache := a.cache
	a.cache = nil
	if a.source.valid && cache != nil {
		cache.recordAuthenticated(a.source.key, a.userID)
	}
}

// Record stores the authenticated source-to-user association. It is a no-op
// when the source is unavailable or the user generation has been retired.
func (a *Authentication) Record() { a.recordAuthenticated() }

// SetProtocolVersion configures the protocol version used by SetUsers and
// HasUsers. PROTOCOL_VERSION_0 (unset) is treated as PROTOCOL_VERSION_3.
func (r *Registry) SetProtocolVersion(version appctlpb.ProtocolVersion) {
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()
	r.protocolVersion.Store(int32(version))
}

// ProtocolVersion returns the effective protocol version configured on the registry.
func (r *Registry) ProtocolVersion() appctlpb.ProtocolVersion {
	v := appctlpb.ProtocolVersion(r.protocolVersion.Load())
	if v == appctlpb.ProtocolVersion_PROTOCOL_VERSION_4 {
		return appctlpb.ProtocolVersion_PROTOCOL_VERSION_4
	}
	return appctlpb.ProtocolVersion_PROTOCOL_VERSION_3
}

// SetClock sets an optional clock used by v4 epoch caching and per-user
// handshake rate limiting. Passing nil restores real system time.
func (r *Registry) SetClock(clock *common.Clock) {
	r.clock.Store(clock)
}

// SetUsers compiles and atomically publishes a new server user generation
// according to the configured protocol version.
func (r *Registry) SetUsers(users map[string]*appctlpb.User) {
	if r.ProtocolVersion() == appctlpb.ProtocolVersion_PROTOCOL_VERSION_4 {
		r.SetUsersV4(users)
		return
	}
	r.SetUsersV3(users)
}

// HasUsers reports whether the configured protocol version's current
// generation contains a usable user.
func (r *Registry) HasUsers() bool {
	if r.ProtocolVersion() == appctlpb.ProtocolVersion_PROTOCOL_VERSION_4 {
		return r.HasUsersV4()
	}
	return r.HasUsersV3()
}

// FlushMetrics publishes cache counter deltas to the metrics registry.
func (r *Registry) FlushMetrics() {
	r.stats.flushTo(registeredSourceUserCacheMetrics)
}

type validatedUserInput struct {
	mapKey string
	user   *appctlpb.User
	name   string
}

// prepareUserInputs validates user names (non-empty, unique, within length
// limit) and returns them sorted deterministically by name.
func prepareUserInputs(users map[string]*appctlpb.User) []validatedUserInput {
	inputs := make([]validatedUserInput, 0, len(users))
	nameCounts := make(map[string]int, len(users))
	for mapKey, u := range users {
		name := ""
		if u != nil {
			name = u.GetName()
		}
		inputs = append(inputs, validatedUserInput{mapKey: mapKey, user: u, name: name})
		nameCounts[name]++
	}

	sort.Slice(inputs, func(i, j int) bool {
		if inputs[i].name == inputs[j].name {
			return inputs[i].mapKey < inputs[j].mapKey
		}
		return inputs[i].name < inputs[j].name
	})

	valid := make([]validatedUserInput, 0, len(inputs))
	loggedDuplicate := make(map[string]struct{})
	loggedEmptyName := false
	for _, input := range inputs {
		if input.name == "" {
			if !loggedEmptyName {
				log.Warnf("Skipping server user with empty name")
				loggedEmptyName = true
			}
			continue
		}
		if nameCounts[input.name] > 1 {
			if _, ok := loggedDuplicate[input.name]; !ok {
				log.Warnf("Skipping duplicate server user name %q", input.name)
				loggedDuplicate[input.name] = struct{}{}
			}
			continue
		}
		if len(input.name) > constant.MaxUserNameLen {
			log.Warnf("Skipping server user %q: name exceeds %d bytes", input.name, constant.MaxUserNameLen)
			continue
		}
		valid = append(valid, input)
	}
	return valid
}

func buildPolicy(user *appctlpb.User) Policy {
	policy := Policy{
		name:            user.GetName(),
		allowPrivateIP:  user.GetAllowPrivateIP(),
		allowLoopbackIP: user.GetAllowLoopbackIP(),
	}
	if len(user.GetQuotas()) > 0 {
		policy.quotas = make([]Quota, 0, len(user.GetQuotas()))
		for _, quota := range user.GetQuotas() {
			policy.quotas = append(policy.quotas, Quota{
				days:      quota.GetDays(),
				megabytes: quota.GetMegabytes(),
			})
		}
	}
	return policy
}

// BuildPolicies snapshots the session policies for a user map.
func BuildPolicies(users map[string]*appctlpb.User) map[string]Policy {
	if len(users) == 0 {
		return nil
	}
	policies := make(map[string]Policy, len(users))
	for _, user := range users {
		if user == nil || user.GetName() == "" {
			continue
		}
		policies[user.GetName()] = buildPolicy(user)
	}
	return policies
}

func userIDWasAttempted(attempted *[sourceUserCacheUsers]uint32, count int, userID uint32) bool {
	for i := 0; i < count; i++ {
		if attempted[i] == userID {
			return true
		}
	}
	return false
}

func markUserIDAttempted(attempted *[sourceUserCacheUsers]uint32, count int, userID uint32) int {
	if count < len(attempted) && !userIDWasAttempted(attempted, count, userID) {
		attempted[count] = userID
		return count + 1
	}
	return count
}

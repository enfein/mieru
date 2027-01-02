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
	"fmt"
	"testing"

	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/cipher"
	"google.golang.org/protobuf/proto"
)

type userDiscoveryBench struct {
	users               []*appctlpb.User
	validHintCiphertext []byte
}

func newUserDiscoveryBench(b *testing.B, userCount int) *userDiscoveryBench {
	b.Helper()
	fixture := &userDiscoveryBench{
		users: make([]*appctlpb.User, userCount),
	}
	credentials := make([][]byte, userCount)
	usersByName := make(map[string]*appctlpb.User, userCount)
	for i := 0; i < userCount; i++ {
		name := fmt.Sprintf("benchmark-user-%05d", i)
		credential := cipher.HashPassword(fmt.Appendf(nil, "benchmark-password-%05d", i), []byte(name))
		fixture.users[i] = makeTestUser(name, credential)
		credentials[i] = credential
		usersByName[name] = fixture.users[i]
	}

	plaintext := newDummyMetadata()
	target := userCount - 1
	targetName := fixture.users[target].GetName()
	fixture.validHintCiphertext = encryptDiscoveryMetadata(
		b, credentials[target], targetName, usersByName, true, plaintext,
	)
	return fixture
}

func (f *userDiscoveryBench) state() *state {
	users := make(map[string]*appctlpb.User, len(f.users))
	for _, user := range f.users {
		users[user.GetName()] = user
	}
	return buildState(users, &sourceUserCacheStats{})
}

func BenchmarkDiscovery(b *testing.B) {
	const warmUserCount = 10000
	warmFixture := newUserDiscoveryBench(b, warmUserCount)
	warmState := warmFixture.state()
	warmTargetID := uint32(len(warmState.users))

	b.Run("Warm", func(b *testing.B) {
		for _, candidateCount := range []int{1, sourceUserCacheUsers} {
			b.Run(fmt.Sprintf("Candidates_%d", candidateCount), func(b *testing.B) {
				source := Source{key: sourceUserCacheTestKey(uint64(400 + candidateCount)), valid: true}
				for userID := uint32(1); userID < uint32(candidateCount); userID++ {
					warmState.cache.recordAuthenticated(source.key, userID)
				}
				warmState.cache.recordAuthenticated(source.key, warmTargetID)
				if result := tryState(warmState, warmFixture.validHintCiphertext, source); result.block == nil {
					b.Fatal("failed to warm server user discovery")
				}

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					result := tryState(warmState, warmFixture.validHintCiphertext, source)
					if result.block == nil || result.origin != matchCachedHint || result.userID != warmTargetID {
						b.Fatalf("warm discovery = (block nil=%t, origin=%d, userID=%d), want cached hint for %d", result.block == nil, result.origin, result.userID, warmTargetID)
					}
				}
			})
		}
	})

	b.Run("RegistryScan", func(b *testing.B) {
		for _, userCount := range []int{100, 10000} {
			b.Run(fmt.Sprintf("Users_%d", userCount), func(b *testing.B) {
				fixture := newUserDiscoveryBench(b, userCount)
				state := fixture.state()
				b.Run("ValidHint", func(b *testing.B) {
					// Populate the prepared decryptors while leaving source lookup disabled.
					if result := tryState(state, fixture.validHintCiphertext, Source{}); result.block == nil {
						b.Fatal("failed to warm cipher trial material")
					}

					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						result := tryState(state, fixture.validHintCiphertext, Source{})
						if result.block == nil || result.userID != uint32(len(state.users)) {
							b.Fatalf("registry scan = (block nil=%t, userID=%d), want user %d", result.block == nil, result.userID, len(state.users))
						}
					}
				})
			})
		}
	})

	b.Run("WarmParallel", func(b *testing.B) {
		b.Run("Candidates_1", func(b *testing.B) {
			source := Source{key: sourceUserCacheTestKey(500), valid: true}
			warmState.cache.recordAuthenticated(source.key, warmTargetID)
			if result := tryState(warmState, warmFixture.validHintCiphertext, source); result.block == nil {
				b.Fatal("failed to warm server user discovery")
			}

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					result := tryState(warmState, warmFixture.validHintCiphertext, source)
					if result.block == nil || result.origin != matchCachedHint || result.userID != warmTargetID {
						b.Errorf("parallel warm discovery = (block nil=%t, origin=%d, userID=%d), want cached hint for %d", result.block == nil, result.origin, result.userID, warmTargetID)
					}
				}
			})
		})
	})
}

func newRegistryV4Bench(b *testing.B, userCount int) (*Registry, cipher.ClientWireNonceProbe, uint32) {
	b.Helper()
	users := make(map[string]*appctlpb.User, userCount)
	var targetMK [cipher.MasterKeySizeV4]byte
	for i := 0; i < userCount; i++ {
		name := fmt.Sprintf("bench-v4-user-%05d", i)
		h := sha256.Sum256([]byte(name))
		users[name] = &appctlpb.User{
			Name:             proto.String(name),
			HashedPasswordV4: proto.String(cipher.FormatHashedPasswordV4(h)),
		}
		if i == userCount-1 {
			targetMK = h
		}
	}

	reg := &Registry{}
	reg.SetProtocolVersion(appctlpb.ProtocolVersion_PROTOCOL_VERSION_4)
	reg.SetUsers(users)

	staticKeys := cipher.DeriveUserStaticKeysV4(targetMK)
	defer staticKeys.Zero()
	nonce, err := cipher.EncodeClientWireNonce(staticKeys.UserHintKey, &staticKeys.UserNonceMasks, cipher.TransportUDPV4, cipher.WireMode48, 16)
	if err != nil {
		b.Fatalf("EncodeClientWireNonce() failed: %v", err)
	}
	probe := cipher.ClassifyClientWireNonce(cipher.TransportUDPV4, nonce, 256, false)
	return reg, probe, uint32(userCount)
}

func BenchmarkDiscoveryV4(b *testing.B) {
	const warmUserCount = 1000
	warmReg, warmProbe, warmTargetID := newRegistryV4Bench(b, warmUserCount)
	warmState := warmReg.usersV4.Load()

	b.Run("Warm", func(b *testing.B) {
		for _, candidateCount := range []int{1, sourceUserCacheUsers} {
			b.Run(fmt.Sprintf("Candidates_%d", candidateCount), func(b *testing.B) {
				source := Source{key: sourceUserCacheTestKey(uint64(600 + candidateCount)), valid: true}
				for uid := uint32(1); uid < uint32(candidateCount); uid++ {
					warmState.cache.recordAuthenticated(source.key, uid)
				}
				warmState.cache.recordAuthenticated(source.key, warmTargetID)

				accept := func(c CandidateV4) bool {
					return c.UserID == warmTargetID && c.WireMode == cipher.WireMode48
				}
				if cand, _, ok := warmReg.DiscoverCachedV4(&warmProbe, source, accept); !ok || !cand.FromCache {
					b.Fatal("failed to warm v4 user discovery")
				}

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					cand, _, ok := warmReg.DiscoverCachedV4(&warmProbe, source, accept)
					if !ok || !cand.FromCache || cand.UserID != warmTargetID {
						b.Fatalf("warm v4 discovery = (ok=%t, fromCache=%t, userID=%d), want cached %d", ok, cand.FromCache, cand.UserID, warmTargetID)
					}
				}
			})
		}
	})

	b.Run("HintMidstateScan", func(b *testing.B) {
		for _, userCount := range []int{100, 1000} {
			b.Run(fmt.Sprintf("Users_%d", userCount), func(b *testing.B) {
				reg, probe, targetID := newRegistryV4Bench(b, userCount)
				accept := func(c CandidateV4) bool {
					return c.UserID == targetID && c.WireMode == cipher.WireMode48
				}
				if cand, _, ok := reg.DiscoverFullV4(&probe, Source{}, accept); !ok || cand.UserID != targetID {
					b.Fatal("failed to verify v4 full scan")
				}

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					cand, _, ok := reg.DiscoverFullV4(&probe, Source{}, accept)
					if !ok || cand.UserID != targetID {
						b.Fatalf("v4 full scan = (ok=%t, userID=%d), want %d", ok, cand.UserID, targetID)
					}
				}
			})
		}
	})

	b.Run("EpochKeysCached", func(b *testing.B) {
		accept := func(c CandidateV4) bool { return c.UserID == warmTargetID }
		cand, _, ok := warmReg.DiscoverFullV4(&warmProbe, Source{}, accept)
		if !ok {
			b.Fatal("DiscoverFullV4() failed")
		}
		const nowSec int64 = 1700000000
		_ = cand.EpochKeys(nowSec)

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ek := cand.EpochKeys(nowSec)
			if ek.Count != 3 {
				b.Fatalf("EpochKeys count = %d, want 3", ek.Count)
			}
		}
	})

	b.Run("WarmParallel", func(b *testing.B) {
		source := Source{key: sourceUserCacheTestKey(700), valid: true}
		warmState.cache.recordAuthenticated(source.key, warmTargetID)
		accept := func(c CandidateV4) bool {
			return c.UserID == warmTargetID && c.WireMode == cipher.WireMode48
		}
		if _, _, ok := warmReg.DiscoverCachedV4(&warmProbe, source, accept); !ok {
			b.Fatal("failed to warm parallel v4 discovery")
		}

		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				cand, _, ok := warmReg.DiscoverCachedV4(&warmProbe, source, accept)
				if !ok || !cand.FromCache || cand.UserID != warmTargetID {
					b.Errorf("parallel warm v4 discovery = (ok=%t, fromCache=%t, userID=%d), want %d", ok, cand.FromCache, cand.UserID, warmTargetID)
				}
			}
		})
	})
}

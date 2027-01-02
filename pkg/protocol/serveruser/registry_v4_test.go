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
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/enfein/mieru/v3/apis/constant"
	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/cipher"
	"github.com/enfein/mieru/v3/pkg/common"
	"google.golang.org/protobuf/proto"
)

func fastDeriveMasterKeyV4(username, password []byte) [cipher.MasterKeySizeV4]byte {
	h := sha256.New()
	h.Write([]byte("test-v4-mk:"))
	h.Write(username)
	h.Write([]byte{0})
	h.Write(password)
	var out [cipher.MasterKeySizeV4]byte
	h.Sum(out[:0])
	return out
}

func makeHashedV4User(name string, masterKey [cipher.MasterKeySizeV4]byte) *appctlpb.User {
	return &appctlpb.User{
		Name:             proto.String(name),
		HashedPasswordV4: proto.String(cipher.FormatHashedPasswordV4(masterKey)),
	}
}

func makeClientWireNonceV4(t testing.TB, masterKey [cipher.MasterKeySizeV4]byte, transportByte, wireMode uint8, headPadLen int) [cipher.ClientWireNonceSize]byte {
	t.Helper()
	staticKeys := cipher.DeriveUserStaticKeysV4(masterKey)
	defer staticKeys.Zero()
	nonce, err := cipher.EncodeClientWireNonce(staticKeys.UserHintKey, &staticKeys.UserNonceMasks, transportByte, wireMode, headPadLen)
	if err != nil {
		t.Fatalf("EncodeClientWireNonce(transport=0x%02x, mode=%d, headPad=%d) failed: %v", transportByte, wireMode, headPadLen, err)
	}
	return nonce
}

func makeUDPProbeFromNonce(nonce [cipher.ClientWireNonceSize]byte, wireLen int, endsWithCRLF bool) cipher.ClientWireNonceProbe {
	return cipher.ClassifyClientWireNonce(cipher.TransportUDPV4, nonce, wireLen, endsWithCRLF)
}

func TestPolicyAllowPrivateAndLoopbackIP(t *testing.T) {
	mkDefault := fastDeriveMasterKeyV4([]byte("default-user"), []byte("pw1"))
	mkPriv := fastDeriveMasterKeyV4([]byte("priv-user"), []byte("pw2"))
	mkBoth := fastDeriveMasterKeyV4([]byte("both-user"), []byte("pw3"))

	users := map[string]*appctlpb.User{
		"default-user": {
			Name:             proto.String("default-user"),
			HashedPasswordV4: proto.String(cipher.FormatHashedPasswordV4(mkDefault)),
			Password:         proto.String("pw1"),
			Quotas: []*appctlpb.Quota{
				{Days: proto.Int32(30), Megabytes: proto.Int32(1024)},
			},
		},
		"priv-user": {
			Name:             proto.String("priv-user"),
			HashedPasswordV4: proto.String(cipher.FormatHashedPasswordV4(mkPriv)),
			Password:         proto.String("pw2"),
			AllowPrivateIP:   proto.Bool(true),
		},
		"both-user": {
			Name:             proto.String("both-user"),
			HashedPasswordV4: proto.String(cipher.FormatHashedPasswordV4(mkBoth)),
			Password:         proto.String("pw3"),
			AllowPrivateIP:   proto.Bool(true),
			AllowLoopbackIP:  proto.Bool(true),
		},
	}

	policies := BuildPolicies(users)
	if p := policies["default-user"]; p.AllowPrivateIP() || p.AllowLoopbackIP() || len(p.Quotas()) != 1 {
		t.Fatalf("default-user policy = %+v, want allowPrivate=false allowLoopback=false quotas=1", p)
	}
	if p := policies["priv-user"]; !p.AllowPrivateIP() || p.AllowLoopbackIP() {
		t.Fatalf("priv-user policy = %+v, want allowPrivate=true allowLoopback=false", p)
	}
	if p := policies["both-user"]; !p.AllowPrivateIP() || !p.AllowLoopbackIP() {
		t.Fatalf("both-user policy = %+v, want allowPrivate=true allowLoopback=true", p)
	}

	reg := &Registry{}
	reg.SetProtocolVersion(appctlpb.ProtocolVersion_PROTOCOL_VERSION_4)
	reg.SetUsers(users)

	nonce := makeClientWireNonceV4(t, mkBoth, cipher.TransportTCPV4, cipher.WireModeOff, 42)
	probe := cipher.ClassifyClientWireNonceTCP(nonce)
	cand, auth, ok := reg.DiscoverV4(&probe, Source{}, func(c CandidateV4) bool {
		return c.Policy().Name() == "both-user"
	})
	if !ok {
		t.Fatal("DiscoverV4() failed to find both-user")
	}
	if !cand.Policy().AllowPrivateIP() || !cand.Policy().AllowLoopbackIP() {
		t.Fatalf("candidate policy = %+v, want allowPrivate=true allowLoopback=true", cand.Policy())
	}
	if !auth.Policy().AllowPrivateIP() || !auth.Policy().AllowLoopbackIP() || auth.UserID() != cand.UserID {
		t.Fatalf("auth policy/userID = (%+v, %d), want allowPrivate=true allowLoopback=true userID=%d", auth.Policy(), auth.UserID(), cand.UserID)
	}
}

func TestSourceFromIPAndAddrPortEquivalence(t *testing.T) {
	tests := []struct {
		name     string
		netAddr  net.Addr
		addrPort netip.AddrPort
		ip       netip.Addr
		wantOK   bool
	}{
		{
			name:     "IPv4",
			netAddr:  &net.UDPAddr{IP: net.ParseIP("198.51.100.7"), Port: 12345},
			addrPort: netip.MustParseAddrPort("198.51.100.7:54321"),
			ip:       netip.MustParseAddr("198.51.100.7"),
			wantOK:   true,
		},
		{
			name:     "IPv4MappedIPv6",
			netAddr:  &net.TCPAddr{IP: net.ParseIP("198.51.100.7"), Port: 80},
			addrPort: netip.MustParseAddrPort("[::ffff:198.51.100.7]:443"),
			ip:       netip.MustParseAddr("::ffff:198.51.100.7"),
			wantOK:   true,
		},
		{
			name:     "IPv6WithZone",
			netAddr:  &net.UDPAddr{IP: net.ParseIP("2001:db8::42"), Port: 9000, Zone: "eth0"},
			addrPort: netip.MustParseAddrPort("[2001:db8::42%eth1]:9001"),
			ip:       netip.MustParseAddr("2001:db8::42%eth2"),
			wantOK:   true,
		},
		{
			name:     "Invalid",
			netAddr:  nil,
			addrPort: netip.AddrPort{},
			ip:       netip.Addr{},
			wantOK:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sAddr := SourceFromAddr(tc.netAddr)
			sAP := SourceFromAddrPort(tc.addrPort)
			sIP := SourceFromIP(tc.ip)
			if sAddr.valid != tc.wantOK || sAP.valid != tc.wantOK || sIP.valid != tc.wantOK {
				t.Fatalf("valid = (addr=%t, ap=%t, ip=%t), want %t", sAddr.valid, sAP.valid, sIP.valid, tc.wantOK)
			}
			if sAddr.key != sAP.key || sAddr.key != sIP.key {
				t.Fatalf("keys differ: addr=%x ap=%x ip=%x", sAddr.key, sAP.key, sIP.key)
			}
		})
	}
}

func TestBuildStateV4ValidationAndContiguousMidstates(t *testing.T) {
	if got := unsafe.Sizeof(cipher.HintMidstate{}); got != 64 {
		t.Fatalf("sizeof(cipher.HintMidstate) = %d, want 64", got)
	}

	mkA := fastDeriveMasterKeyV4([]byte("a-user"), []byte("pw-a"))
	mkZ := fastDeriveMasterKeyV4([]byte("z-user"), []byte("pw-z"))

	reg := &Registry{deriveMasterKeyV4: fastDeriveMasterKeyV4}
	reg.SetProtocolVersion(appctlpb.ProtocolVersion_PROTOCOL_VERSION_4)
	reg.SetUsers(map[string]*appctlpb.User{
		"empty": {Password: proto.String("pw")},
		"long":  {Name: proto.String(strings.Repeat("x", constant.MaxUserNameLen+1)), Password: proto.String("pw")},
		"dup1":  {Name: proto.String("dup"), Password: proto.String("pw1")},
		"dup2":  {Name: proto.String("dup"), Password: proto.String("pw2")},
		"badhex": {
			Name:             proto.String("bad-hex"),
			Password:         proto.String("must-not-fallback-to-raw"),
			HashedPasswordV4: proto.String(strings.Repeat("z", cipher.HashedPasswordLenV4)),
		},
		"shorthex": {
			Name:             proto.String("short-hex"),
			Password:         proto.String("must-not-fallback-to-raw"),
			HashedPasswordV4: proto.String("deadbeef"),
		},
		"v3only": {
			Name:           proto.String("v3-only"),
			HashedPassword: proto.String(strings.Repeat("ab", 32)),
		},
		"niluser": nil,
		"map-z": {
			Name:             proto.String("z-user"),
			HashedPasswordV4: proto.String(strings.ToUpper(cipher.FormatHashedPasswordV4(mkZ))),
		},
		"map-a": {
			Name:     proto.String("a-user"),
			Password: proto.String("pw-a"),
		},
	})

	if !reg.HasUsers() || !reg.HasUsersV4() || reg.HasUsersV3() {
		t.Fatalf("HasUsers=(%t, v4=%t, v3=%t), want (true, true, false)", reg.HasUsers(), reg.HasUsersV4(), reg.HasUsersV3())
	}

	st := reg.usersV4.Load()
	if len(st.users) != 2 || len(st.hintMidstates) != 2 {
		t.Fatalf("compiled counts = (users=%d, midstates=%d), want (2, 2)", len(st.users), len(st.hintMidstates))
	}
	if st.users[0].name != "a-user" || st.users[0].id != 1 || st.users[0].masterKey != mkA {
		t.Fatalf("user[0] = (id=%d, name=%q), want (1, a-user)", st.users[0].id, st.users[0].name)
	}
	if st.users[1].name != "z-user" || st.users[1].id != 2 || st.users[1].masterKey != mkZ {
		t.Fatalf("user[1] = (id=%d, name=%q), want (2, z-user)", st.users[1].id, st.users[1].name)
	}

	stride := uintptr(unsafe.Pointer(&st.hintMidstates[1])) - uintptr(unsafe.Pointer(&st.hintMidstates[0]))
	if stride != 64 {
		t.Fatalf("hintMidstates element stride = %d bytes, want 64", stride)
	}
}

func TestSetUsersV4RealBcryptAndAllModesDiscovery(t *testing.T) {
	const rawName, rawPass = "real-raw-user", "correct-horse-battery-staple"
	const hashedName, hashedPass = "real-hashed-user", "another-strong-password-123"

	rawMK := cipher.DeriveMasterKeyV4([]byte(rawName), []byte(rawPass))
	hashedMK := cipher.DeriveMasterKeyV4([]byte(hashedName), []byte(hashedPass))

	reg := &Registry{}
	reg.SetProtocolVersion(appctlpb.ProtocolVersion_PROTOCOL_VERSION_4)
	reg.SetUsers(map[string]*appctlpb.User{
		rawName: {
			Name:     proto.String(rawName),
			Password: proto.String(rawPass),
		},
		hashedName: makeHashedV4User(hashedName, hashedMK),
	})

	modes := []uint8{
		cipher.WireModeOff,
		cipher.WireMode32,
		cipher.WireMode40,
		cipher.WireMode48,
		cipher.WireModeASCII,
	}

	for _, tc := range []struct {
		name      string
		masterKey [cipher.MasterKeySizeV4]byte
		transport uint8
		headPad   int
		wireLen   int
		crlf      bool
	}{
		{name: rawName, masterKey: rawMK, transport: cipher.TransportTCPV4, headPad: 200, wireLen: -1},
		{name: hashedName, masterKey: hashedMK, transport: cipher.TransportUDPV4, headPad: 63, wireLen: 256, crlf: true},
	} {
		for _, mode := range modes {
			nonce := makeClientWireNonceV4(t, tc.masterKey, tc.transport, mode, tc.headPad)
			var probe cipher.ClientWireNonceProbe
			if tc.transport == cipher.TransportTCPV4 {
				probe = cipher.ClassifyClientWireNonceTCP(nonce)
			} else {
				probe = makeUDPProbeFromNonce(nonce, tc.wireLen, tc.crlf)
			}

			cand, auth, ok := reg.DiscoverV4(&probe, Source{}, func(c CandidateV4) bool {
				return c.Policy().Name() == tc.name && c.WireMode == mode && int(c.HeadPadLen) == tc.headPad
			})
			if !ok {
				t.Fatalf("DiscoverV4(user=%q, transport=0x%02x, mode=%d) did not match", tc.name, tc.transport, mode)
			}
			if !auth.Valid() || auth.Policy().Name() != tc.name {
				t.Fatalf("invalid auth for %q: valid=%t name=%q", tc.name, auth.Valid(), auth.Policy().Name())
			}

			const nowSec int64 = 1700000123
			ek := cand.EpochKeys(nowSec)
			wantEpoch := cipher.EpochIndexV4(nowSec)
			wantBase := cipher.DeriveEpochBaseKeyV4(tc.masterKey)
			wantKey := cipher.DeriveEpochKeyV4(wantBase, wantEpoch)
			if ek.Count != 3 || ek.Epochs[0] != wantEpoch || ek.Keys[0] != wantKey {
				t.Fatalf("EpochKeys mismatch for %q: count=%d epoch0=%d want=%d", tc.name, ek.Count, ek.Epochs[0], wantEpoch)
			}
		}
	}
}

func TestSetUsersV4ParallelDerivationAndReloadCacheReuse(t *testing.T) {
	var bcryptCalls atomic.Int64
	var activeWorkers atomic.Int64
	var maxConcurrency atomic.Int64
	started := make(chan struct{}, 64)
	release := make(chan struct{})
	var gateActive atomic.Bool
	gateActive.Store(true)

	reg := &Registry{
		deriveMasterKeyV4: func(username, password []byte) [cipher.MasterKeySizeV4]byte {
			bcryptCalls.Add(1)
			cur := activeWorkers.Add(1)
			for {
				prev := maxConcurrency.Load()
				if cur <= prev || maxConcurrency.CompareAndSwap(prev, cur) {
					break
				}
			}
			if gateActive.Load() {
				started <- struct{}{}
				<-release
			}
			activeWorkers.Add(-1)
			return fastDeriveMasterKeyV4(username, password)
		},
	}

	const rawUserCount = 8
	mkHashed := fastDeriveMasterKeyV4([]byte("hashed-user"), []byte("hashed-pw"))
	users1 := make(map[string]*appctlpb.User, rawUserCount+1)
	for i := 0; i < rawUserCount; i++ {
		name := fmt.Sprintf("raw-user-%02d", i)
		users1[name] = &appctlpb.User{
			Name:     proto.String(name),
			Password: proto.String(fmt.Sprintf("pw-%02d", i)),
		}
	}
	users1["hashed-user"] = makeHashedV4User("hashed-user", mkHashed)

	done := make(chan struct{})
	go func() {
		reg.SetUsersV4(users1)
		close(done)
	}()

	expectedWorkers := runtime.GOMAXPROCS(0)
	if expectedWorkers > rawUserCount {
		expectedWorkers = rawUserCount
	}
	for i := 0; i < expectedWorkers; i++ {
		<-started
	}
	gateActive.Store(false)
	close(release)
	<-done

	if got := bcryptCalls.Load(); got != rawUserCount {
		t.Fatalf("initial bcrypt calls = %d, want %d (hashedPasswordV4 must not invoke bcrypt)", got, rawUserCount)
	}
	if expectedWorkers > 1 && maxConcurrency.Load() < 2 {
		t.Fatalf("max parallel bcrypt workers = %d, want >= 2 with GOMAXPROCS=%d", maxConcurrency.Load(), runtime.GOMAXPROCS(0))
	}

	gen1 := reg.usersV4.Load()
	u0MasksGen1 := gen1.nonceMasks[gen1.byName["raw-user-00"]]
	hashedMasksGen1 := gen1.nonceMasks[gen1.byName["hashed-user"]]

	// Reload 2:
	// - raw-user-00: unchanged password, updated AllowPrivateIP & Quotas -> cache hit (0 bcrypt, reuses nonceMasks, updates Policy).
	// - raw-user-01: changed password -> cache miss (1 bcrypt).
	// - raw-user-02: migrated to hashedPasswordV4 with matching masterKey -> cache hit (0 bcrypt, reuses nonceMasks).
	// - hashed-user: unchanged hashedPasswordV4 -> cache hit (0 bcrypt, reuses nonceMasks).
	// - new-raw-user: brand new raw password -> cache miss (1 bcrypt).
	// - raw-user-03..07: removed.
	mk02 := fastDeriveMasterKeyV4([]byte("raw-user-02"), []byte("pw-02"))
	u02MasksGen1 := gen1.nonceMasks[gen1.byName["raw-user-02"]]

	bcryptCalls.Store(0)
	reg.SetUsersV4(map[string]*appctlpb.User{
		"raw-user-00": {
			Name:           proto.String("raw-user-00"),
			Password:       proto.String("pw-00"),
			AllowPrivateIP: proto.Bool(true),
			Quotas:         []*appctlpb.Quota{{Days: proto.Int32(7), Megabytes: proto.Int32(500)}},
		},
		"raw-user-01": {
			Name:     proto.String("raw-user-01"),
			Password: proto.String("pw-01-changed"),
		},
		"raw-user-02":  makeHashedV4User("raw-user-02", mk02),
		"hashed-user":  makeHashedV4User("hashed-user", mkHashed),
		"new-raw-user": {Name: proto.String("new-raw-user"), Password: proto.String("new-pw")},
	})

	if got := bcryptCalls.Load(); got != 2 {
		t.Fatalf("reload bcrypt calls = %d, want 2 (only changed raw-user-01 and new-raw-user)", got)
	}
	if gen1.cache.loadTable() != nil {
		t.Fatal("previous generation cache table was not retired on reload")
	}

	gen2 := reg.usersV4.Load()
	u0IdxGen2 := gen2.byName["raw-user-00"]
	u0Gen2 := &gen2.users[u0IdxGen2]
	if gen2.nonceMasks[u0IdxGen2] != u0MasksGen1 {
		t.Fatal("unchanged raw user did not reuse compiled nonceMasks across reload")
	}
	if !u0Gen2.policy.AllowPrivateIP() || len(u0Gen2.policy.Quotas()) != 1 {
		t.Fatalf("unchanged raw user did not update Policy on reload: %+v", u0Gen2.policy)
	}
	if gen2.nonceMasks[gen2.byName["raw-user-02"]] != u02MasksGen1 {
		t.Fatal("raw->hashedPasswordV4 user with same masterKey did not reuse compiled nonceMasks")
	}
	if gen2.nonceMasks[gen2.byName["hashed-user"]] != hashedMasksGen1 {
		t.Fatal("unchanged hashedPasswordV4 user did not reuse compiled nonceMasks")
	}
	if _, ok := gen2.byName["raw-user-03"]; ok {
		t.Fatal("removed user still present after reload")
	}
}

func TestEpochKeyCacheV4OrderingReuseAndZeroEdge(t *testing.T) {
	mk := fastDeriveMasterKeyV4([]byte("epoch-user"), []byte("pw"))
	epochBase := cipher.DeriveEpochBaseKeyV4(mk)

	reg := &Registry{}
	reg.SetUsersV4(userMap(makeHashedV4User("epoch-user", mk)))

	nonce := makeClientWireNonceV4(t, mk, cipher.TransportUDPV4, cipher.WireModeOff, 10)
	probe := makeUDPProbeFromNonce(nonce, 120, false)
	cand, _, ok := reg.DiscoverV4(&probe, Source{}, func(CandidateV4) bool { return true })
	if !ok {
		t.Fatal("DiscoverV4() failed")
	}

	// Epoch 0 edge case (unixSec < 120): must not underflow E_now - 1.
	ek0 := cand.EpochKeys(45)
	if ek0.Count != 2 || ek0.Epochs[0] != 0 || ek0.Epochs[1] != 1 {
		t.Fatalf("epoch 0 = (count=%d, epochs=%v), want (2, [0, 1])", ek0.Count, ek0.Epochs[:ek0.Count])
	}
	if ek0.Keys[0] != cipher.DeriveEpochKeyV4(epochBase, 0) || ek0.Keys[1] != cipher.DeriveEpochKeyV4(epochBase, 1) {
		t.Fatal("epoch 0 keys mismatch")
	}

	// Normal epoch E = 1000: order must be [1000, 999, 1001].
	const baseSec int64 = 1000 * cipher.EpochDurationSecV4
	ek1000 := cand.EpochKeys(baseSec + 17)
	wantEpochs := [3]uint64{1000, 999, 1001}
	if ek1000.Count != 3 || ek1000.Epochs != wantEpochs {
		t.Fatalf("epoch 1000 = (count=%d, epochs=%v), want (3, %v)", ek1000.Count, ek1000.Epochs, wantEpochs)
	}
	for i, ep := range wantEpochs {
		if want := cipher.DeriveEpochKeyV4(epochBase, ep); ek1000.Keys[i] != want {
			t.Fatalf("epoch %d key mismatch at index %d", ep, i)
		}
	}

	// Cache hit within the same epoch returns identical snapshot pointer.
	snap1 := cand.user.epochCache.snap.Load()
	ek1000Again := cand.EpochKeys(baseSec + 119)
	snap2 := cand.user.epochCache.snap.Load()
	if snap1 != snap2 || ek1000Again != ek1000 {
		t.Fatal("same-epoch lookup did not reuse cached snapshot")
	}

	// Advance to epoch 1001: order must be [1001, 1000, 1002] with exact keys.
	ek1001 := cand.EpochKeys(baseSec + cipher.EpochDurationSecV4)
	wantEpochsNext := [3]uint64{1001, 1000, 1002}
	if ek1001.Count != 3 || ek1001.Epochs != wantEpochsNext {
		t.Fatalf("epoch 1001 = (count=%d, epochs=%v), want (3, %v)", ek1001.Count, ek1001.Epochs, wantEpochsNext)
	}
	for i, ep := range wantEpochsNext {
		if want := cipher.DeriveEpochKeyV4(epochBase, ep); ek1001.Keys[i] != want {
			t.Fatalf("epoch %d key mismatch at index %d", ep, i)
		}
	}

	// Concurrent reads across epoch boundaries under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				sec := baseSec + int64((i+id)%5)*cipher.EpochDurationSecV4
				ek := cand.EpochKeys(sec)
				ep := cipher.EpochIndexV4(sec)
				if ek.Count != 3 || ek.Epochs[0] != ep || ek.Keys[0] != cipher.DeriveEpochKeyV4(epochBase, ep) {
					t.Errorf("concurrent EpochKeys(%d) returned wrong epoch/key", sec)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestPerUserHandshakeRateLimiterV4(t *testing.T) {
	mkA := fastDeriveMasterKeyV4([]byte("rate-user-a"), []byte("pw-a"))
	mkB := fastDeriveMasterKeyV4([]byte("rate-user-b"), []byte("pw-b"))

	var clk common.Clock
	start := time.Unix(1700000000, 0)
	clk.SetTime(start)

	reg := &Registry{}
	reg.SetUsersV4(userMap(makeHashedV4User("rate-user-a", mkA), makeHashedV4User("rate-user-b", mkB)))
	// SetClock after SetUsersV4 to verify dynamic clock binding.
	reg.SetClock(&clk)

	nonceA := makeClientWireNonceV4(t, mkA, cipher.TransportTCPV4, cipher.WireModeOff, 0)
	probeA := cipher.ClassifyClientWireNonceTCP(nonceA)
	candA, _, ok := reg.DiscoverV4(&probeA, Source{}, func(c CandidateV4) bool { return c.Policy().Name() == "rate-user-a" })
	if !ok {
		t.Fatal("DiscoverV4() failed for rate-user-a")
	}

	nonceB := makeClientWireNonceV4(t, mkB, cipher.TransportTCPV4, cipher.WireModeOff, 0)
	probeB := cipher.ClassifyClientWireNonceTCP(nonceB)
	candB, _, ok := reg.DiscoverV4(&probeB, Source{}, func(c CandidateV4) bool { return c.Policy().Name() == "rate-user-b" })
	if !ok {
		t.Fatal("DiscoverV4() failed for rate-user-b")
	}

	// Exhaust exact 250 burst for user A.
	for i := 0; i < DefaultHandshakeBurstV4; i++ {
		if !candA.AllowHandshake() {
			t.Fatalf("user A denied at burst attempt %d/%d", i+1, DefaultHandshakeBurstV4)
		}
	}
	if candA.AllowHandshake() {
		t.Fatal("user A allowed beyond 250 burst")
	}

	// User B must be completely unaffected by user A's exhaustion.
	for i := 0; i < DefaultHandshakeBurstV4; i++ {
		if !candB.AllowHandshake() {
			t.Fatalf("user B denied at burst attempt %d/%d", i+1, DefaultHandshakeBurstV4)
		}
	}
	if candB.AllowHandshake() {
		t.Fatal("user B allowed beyond 250 burst")
	}

	// 10ms refill = 1 token at 100/s.
	clk.Advance(10 * time.Millisecond)
	if !candA.AllowHandshake() {
		t.Fatal("user A should be allowed after 10ms refill")
	}
	if candA.AllowHandshake() {
		t.Fatal("user A should be denied after consuming 10ms token")
	}

	// 1s refill = 100 tokens.
	clk.Advance(1 * time.Second)
	for i := 0; i < DefaultHandshakeRatePerSecV4; i++ {
		if !candA.AllowHandshake() {
			t.Fatalf("user A denied at 1s refill attempt %d/%d", i+1, DefaultHandshakeRatePerSecV4)
		}
	}
	if candA.AllowHandshake() {
		t.Fatal("user A allowed beyond 100/s sustained refill")
	}

	// Backward clock step must not add tokens or panic.
	clk.Advance(-5 * time.Second)
	if candA.AllowHandshake() {
		t.Fatal("user A allowed after backward clock jump")
	}

	// Large forward jump must cap at burst 250 (never overflow or exceed burst).
	clk.SetTime(start.Add(24 * time.Hour))
	for i := 0; i < DefaultHandshakeBurstV4; i++ {
		if !candA.AllowHandshake() {
			t.Fatalf("user A denied after full refill at attempt %d/%d", i+1, DefaultHandshakeBurstV4)
		}
	}
	if candA.AllowHandshake() {
		t.Fatal("user A allowed beyond burst cap after 24h idle")
	}
}

func TestDiscoverV4CGNATCacheAndMandatoryFallthrough(t *testing.T) {
	mkA := fastDeriveMasterKeyV4([]byte("cgnat-user-a"), []byte("pw-a"))
	mkB := fastDeriveMasterKeyV4([]byte("cgnat-user-b"), []byte("pw-b"))

	reg := &Registry{}
	reg.SetUsersV4(userMap(makeHashedV4User("cgnat-user-a", mkA), makeHashedV4User("cgnat-user-b", mkB)))

	cgnatSource := SourceFromIP(netip.MustParseAddr("198.51.100.42"))

	// 1. Cold arrival from user A: cache miss -> full scan -> Record() warms cache.
	nonceA := makeClientWireNonceV4(t, mkA, cipher.TransportUDPV4, cipher.WireMode48, 12)
	probeA := makeUDPProbeFromNonce(nonceA, 200, false)
	candA, authA, ok := reg.DiscoverV4(&probeA, cgnatSource, func(c CandidateV4) bool {
		return c.Policy().Name() == "cgnat-user-a" && c.WireMode == cipher.WireMode48
	})
	if !ok || candA.FromCache {
		t.Fatalf("cold user A = (ok=%t, fromCache=%t), want (true, false)", ok, candA.FromCache)
	}
	authA.Record()
	// Calling Record() a second time must be a harmless no-op.
	authA.Record()

	// 2. Warm arrival from user A: hits sourceUserCache directly without full scan.
	candAWarm, _, ok := reg.DiscoverV4(&probeA, cgnatSource, func(c CandidateV4) bool {
		return c.Policy().Name() == "cgnat-user-a" && c.WireMode == cipher.WireMode48
	})
	if !ok || !candAWarm.FromCache {
		t.Fatalf("warm user A = (ok=%t, fromCache=%t), want (true, true)", ok, candAWarm.FromCache)
	}

	// 3. Co-tenant user B arrives from the SAME CGNAT IP:
	//    - Split UDP path: DiscoverCachedV4 must miss/fail; DiscoverFullV4 must find user B.
	nonceB := makeClientWireNonceV4(t, mkB, cipher.TransportUDPV4, cipher.WireModeASCII, 5)
	probeB := makeUDPProbeFromNonce(nonceB, 200, true)
	if _, _, ok := reg.DiscoverCachedV4(&probeB, cgnatSource, func(c CandidateV4) bool {
		return c.Policy().Name() == "cgnat-user-b" && c.WireMode == cipher.WireModeASCII
	}); ok {
		t.Fatal("DiscoverCachedV4 unexpectedly matched uncached co-tenant user B")
	}
	candB, authB, ok := reg.DiscoverFullV4(&probeB, cgnatSource, func(c CandidateV4) bool {
		return c.Policy().Name() == "cgnat-user-b" && c.WireMode == cipher.WireModeASCII
	})
	if !ok || candB.FromCache {
		t.Fatalf("DiscoverFullV4 user B = (ok=%t, fromCache=%t), want (true, false)", ok, candB.FromCache)
	}
	authB.Record()

	// 4. Now BOTH user A and user B hit DiscoverCachedV4 from the shared CGNAT IP.
	if cand, _, ok := reg.DiscoverCachedV4(&probeA, cgnatSource, func(c CandidateV4) bool {
		return c.Policy().Name() == "cgnat-user-a" && c.WireMode == cipher.WireMode48
	}); !ok || !cand.FromCache {
		t.Fatalf("warm CGNAT user A = (ok=%t, fromCache=%t), want (true, true)", ok, cand.FromCache)
	}
	if cand, _, ok := reg.DiscoverCachedV4(&probeB, cgnatSource, func(c CandidateV4) bool {
		return c.Policy().Name() == "cgnat-user-b" && c.WireMode == cipher.WireModeASCII
	}); !ok || !cand.FromCache {
		t.Fatalf("warm CGNAT user B = (ok=%t, fromCache=%t), want (true, true)", ok, cand.FromCache)
	}

	// 5. Even when a cached user matches the hint but AEAD fails (accept returns false),
	//    DiscoverV4 must fall through to the full scan without retrying that cached userID.
	seenUserIDs := make(map[uint32]int)
	if _, _, ok := reg.DiscoverV4(&probeA, cgnatSource, func(c CandidateV4) bool {
		seenUserIDs[c.UserID]++
		return false
	}); ok {
		t.Fatal("DiscoverV4 unexpectedly succeeded when accept always returns false")
	}
	if seenUserIDs[candA.UserID] != 1 {
		t.Fatalf("cached user A was tried %d times, want 1 (no duplicate trial during fallthrough)", seenUserIDs[candA.UserID])
	}

	stats := reg.stats.load()
	if stats.authenticationHits != 3 {
		t.Fatalf("authenticationHits = %d, want 3", stats.authenticationHits)
	}
	if stats.fullFallbacks != 3 {
		t.Fatalf("fullFallbacks = %d, want 3 (cold A + full B + rejected fallthrough)", stats.fullFallbacks)
	}
}

func TestDiscoverV4ConcurrentReloadsRace(t *testing.T) {
	const userCount = 16
	masterKeys := make([][cipher.MasterKeySizeV4]byte, userCount)
	users := make(map[string]*appctlpb.User, userCount)
	probes := make([]cipher.ClientWireNonceProbe, userCount)

	for i := 0; i < userCount; i++ {
		name := fmt.Sprintf("race-user-%02d", i)
		mk := fastDeriveMasterKeyV4([]byte(name), []byte(fmt.Sprintf("pw-%02d", i)))
		masterKeys[i] = mk
		users[name] = makeHashedV4User(name, mk)
		nonce := makeClientWireNonceV4(t, mk, cipher.TransportTCPV4, cipher.WireModeOff, i)
		probes[i] = cipher.ClassifyClientWireNonceTCP(nonce)
	}

	reg := &Registry{deriveMasterKeyV4: fastDeriveMasterKeyV4}
	reg.SetProtocolVersion(appctlpb.ProtocolVersion_PROTOCOL_VERSION_4)
	reg.SetUsers(users)

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Concurrent hot-reloaders.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			reg.SetUsers(users)
		}
		close(stop)
	}()

	// Concurrent discoverers + cache recorders + epoch/limiter checks.
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			var addr [16]byte
			binary.BigEndian.PutUint64(addr[8:16], uint64(worker+1))
			src := Source{key: addr, valid: true}
			for {
				select {
				case <-stop:
					return
				default:
				}
				idx := worker % userCount
				wantName := fmt.Sprintf("race-user-%02d", idx)
				cand, auth, ok := reg.DiscoverV4(&probes[idx], src, func(c CandidateV4) bool {
					return c.Policy().Name() == wantName
				})
				if !ok {
					t.Errorf("DiscoverV4 failed for %q during concurrent reload", wantName)
					return
				}
				_ = cand.EpochKeys(1700000000)
				_ = cand.AllowHandshake()
				auth.Record()
			}
		}(g)
	}

	wg.Wait()
}

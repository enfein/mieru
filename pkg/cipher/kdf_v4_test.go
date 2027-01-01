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
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/blowfish"
	"golang.org/x/crypto/chacha20"
)

// referenceDeriveMasterKeyV4 is an independent implementation using
// direct HMAC-SHA256 for HKDF-Extract to cross-check DeriveMasterKeyV4.
func referenceDeriveMasterKeyV4(username, password []byte) [MasterKeySizeV4]byte {
	pwInput := append([]byte("mieru-v4-bcrypt-pw\x00"), password...)
	pwDigest := sha512.Sum512(pwInput)

	saltInput := make([]byte, 0, len("mieru-v4-bcrypt-salt\x00")+2+len(username))
	saltInput = append(saltInput, "mieru-v4-bcrypt-salt\x00"...)
	saltInput = binary.BigEndian.AppendUint16(saltInput, uint16(len(username)))
	saltInput = append(saltInput, username...)
	saltDigest := sha512.Sum512(saltInput)

	c, err := blowfish.NewSaltedCipher(pwDigest[:], saltDigest[:])
	if err != nil {
		panic(err)
	}
	for round := 0; round < 1024; round++ {
		blowfish.ExpandKey(pwDigest[:], c)
		blowfish.ExpandKey(saltDigest[:], c)
	}

	buf := []byte("OxychromaticBlowfishSwatDynamite")
	for _, off := range []int{0, 8, 16, 24} {
		for i := 0; i < 64; i++ {
			c.Encrypt(buf[off:off+8], buf[off:off+8])
		}
	}

	mac := hmac.New(sha256.New, saltDigest[:32])
	mac.Write(buf[:32])
	mac.Write(pwDigest[:32])
	var out [MasterKeySizeV4]byte
	copy(out[:], mac.Sum(nil))
	return out
}

func TestDeriveMasterKeyV4Reference(t *testing.T) {
	tests := []struct {
		name     string
		username string
		password string
		wantHex  string
	}{
		{
			name:     "standard",
			username: "alice",
			password: "correct-horse-battery-staple",
			wantHex:  "3a64ddc841e7bb60672acd76a437e04c7eed9028594c8563ad9d56b403425d7b",
		},
		{
			name:     "empty_both",
			username: "",
			password: "",
			wantHex:  "b85c21b0195a26bacd44966c1c5517ef3c6a553d6fdd2f29ea81311fa9ffd1d5",
		},
		{
			name:     "utf8_credentials",
			username: "用户-alice",
			password: "密码-xK9mP2vQ8nL4wR7tY1zA5b",
			wantHex:  "725e1d28cbf17d49b7a431f66d0c46daa233061a6c6c9eed9647a88201f2afb7",
		},
		{
			name:     "long_password_over_72_bytes",
			username: "bob",
			password: strings.Repeat("A1!b2@c3#d4$", 10),
			wantHex:  "ef3535afea78ffa2d3aa0dfab9113499ac28f1f067f780fd9547c5d392ac4a4e",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveMasterKeyV4([]byte(tc.username), []byte(tc.password))
			want := referenceDeriveMasterKeyV4([]byte(tc.username), []byte(tc.password))
			if got != want {
				t.Fatalf("DeriveMasterKeyV4(%q, %q) = %x, want %x", tc.username, tc.password, got, want)
			}
			if formatted := FormatHashedPasswordV4(got); formatted != tc.wantHex {
				t.Fatalf("FormatHashedPasswordV4() = %q, want %q", formatted, tc.wantHex)
			}
			parsed, err := ParseHashedPasswordV4(tc.wantHex)
			if err != nil {
				t.Fatalf("ParseHashedPasswordV4(%q) failed: %v", tc.wantHex, err)
			}
			if parsed != got {
				t.Fatalf("ParseHashedPasswordV4(%q) = %x, want %x", tc.wantHex, parsed, got)
			}
		})
	}
}

func TestDeriveMasterKeyV4DomainSeparation(t *testing.T) {
	pairs := [][2]string{
		{"a", "bc"},
		{"ab", "c"},
		{"bc", "a"},
		{"a\x00b", "c"},
		{"a", "b\x00c"},
	}
	seen := make(map[[MasterKeySizeV4]byte][2]string, len(pairs))
	for _, p := range pairs {
		mk := DeriveMasterKeyV4([]byte(p[0]), []byte(p[1]))
		if prev, exists := seen[mk]; exists {
			t.Fatalf("masterKey collision between %q and %q: %x", prev, p, mk)
		}
		seen[mk] = p
	}
}

func TestDeriveMasterKeyV4UsernameLengthBounds(t *testing.T) {
	// Max allowed username length (65535) must succeed.
	maxUser := make([]byte, 65535)
	for i := range maxUser {
		maxUser[i] = 'u'
	}
	got := DeriveMasterKeyV4(maxUser, []byte("password123456"))
	want := referenceDeriveMasterKeyV4(maxUser, []byte("password123456"))
	if got != want {
		t.Fatalf("DeriveMasterKeyV4(65535-byte user) mismatch: got %x, want %x", got, want)
	}

	// Oversized username length (65536) must panic.
	defer func() {
		if recover() == nil {
			t.Fatal("DeriveMasterKeyV4 did not panic for 65536-byte username")
		}
	}()
	DeriveMasterKeyV4(make([]byte, 65536), []byte("password123456"))
}

func TestFormatAndParseHashedPasswordV4(t *testing.T) {
	var sampleKey [MasterKeySizeV4]byte
	for i := range sampleKey {
		sampleKey[i] = byte(i*7 + 3)
	}
	sampleHex := hex.EncodeToString(sampleKey[:])

	formatted := FormatHashedPasswordV4(sampleKey)
	if formatted != sampleHex {
		t.Fatalf("FormatHashedPasswordV4() = %q, want %q", formatted, sampleHex)
	}
	if len(formatted) != HashedPasswordLenV4 {
		t.Fatalf("len(FormatHashedPasswordV4()) = %d, want %d", len(formatted), HashedPasswordLenV4)
	}

	tests := []struct {
		name    string
		input   string
		wantKey [MasterKeySizeV4]byte
		wantErr bool
	}{
		{
			name:    "valid_lowercase",
			input:   sampleHex,
			wantKey: sampleKey,
		},
		{
			name:    "valid_uppercase_hex",
			input:   strings.ToUpper(sampleHex),
			wantKey: sampleKey,
		},
		{
			name:    "valid_mixed_case_hex",
			input:   strings.ToUpper(sampleHex[:32]) + sampleHex[32:],
			wantKey: sampleKey,
		},
		{
			name:    "valid_all_zero",
			input:   strings.Repeat("00", 32),
			wantKey: [MasterKeySizeV4]byte{},
		},
		{
			name:    "empty",
			input:   "",
			wantErr: true,
		},
		{
			name:    "prefixed_v4_rejected",
			input:   "v4:" + sampleHex,
			wantErr: true,
		},
		{
			name:    "too_short_hex",
			input:   sampleHex[:62],
			wantErr: true,
		},
		{
			name:    "too_long_hex",
			input:   sampleHex + "00",
			wantErr: true,
		},
		{
			name:    "odd_length_hex",
			input:   sampleHex[:63],
			wantErr: true,
		},
		{
			name:    "invalid_hex_chars",
			input:   strings.Repeat("zz", 32),
			wantErr: true,
		},
		{
			name:    "trailing_whitespace",
			input:   sampleHex + " ",
			wantErr: true,
		},
		{
			name:    "leading_whitespace",
			input:   " " + sampleHex,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseHashedPasswordV4(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseHashedPasswordV4(%q) succeeded with %x, want error", tc.input, got)
				}
				var zero [MasterKeySizeV4]byte
				if got != zero {
					t.Fatalf("ParseHashedPasswordV4(%q) returned non-zero key on error: %x", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseHashedPasswordV4(%q) failed: %v", tc.input, err)
			}
			if got != tc.wantKey {
				t.Fatalf("ParseHashedPasswordV4(%q) = %x, want %x", tc.input, got, tc.wantKey)
			}
		})
	}
}

func TestMasterKeyCacheV4LRUEvictionAndZeroization(t *testing.T) {
	var deriveCalls atomic.Int32
	fakeDerive := func(username, password []byte) [MasterKeySizeV4]byte {
		deriveCalls.Add(1)
		h := sha256.New()
		h.Write(username)
		h.Write([]byte{0})
		h.Write(password)
		var mk [MasterKeySizeV4]byte
		copy(mk[:], h.Sum(nil))
		return mk
	}

	cache := newMasterKeyCacheV4(3, fakeDerive)

	k1 := cache.GetOrDerive([]byte("u1"), []byte("p1"))
	k2 := cache.GetOrDerive([]byte("u2"), []byte("p2"))
	k3 := cache.GetOrDerive([]byte("u3"), []byte("p3"))
	if cache.Len() != 3 || deriveCalls.Load() != 3 {
		t.Fatalf("after 3 inserts: len=%d calls=%d, want 3/3", cache.Len(), deriveCalls.Load())
	}

	// Capture pointer to u2's entry before u1 is refreshed and u2 becomes LRU.
	u2Key := masterKeyCacheKeyV4{username: "u2", pwHash: sha256.Sum256([]byte("p2"))}
	cache.mu.Lock()
	u2Entry := cache.entries[u2Key].Value.(*masterKeyLRUEntryV4)
	cache.mu.Unlock()

	// Access u1 so u2 becomes the least-recently-used entry.
	if got := cache.GetOrDerive([]byte("u1"), []byte("p1")); got != k1 {
		t.Fatalf("cached u1 key mismatch: got %x, want %x", got, k1)
	}
	if deriveCalls.Load() != 3 {
		t.Fatalf("cache hit triggered derivation: calls=%d, want 3", deriveCalls.Load())
	}

	// Insert u4: must evict u2 and zero u2Entry's secrets.
	k4 := cache.GetOrDerive([]byte("u4"), []byte("p4"))
	if cache.Len() != 3 || deriveCalls.Load() != 4 {
		t.Fatalf("after eviction: len=%d calls=%d, want 3/4", cache.Len(), deriveCalls.Load())
	}
	var zeroKey [MasterKeySizeV4]byte
	if u2Entry.masterKey != zeroKey {
		t.Fatalf("evicted masterKey was not zeroed: %x", u2Entry.masterKey)
	}
	if u2Entry.key.pwHash != zeroKey {
		t.Fatalf("evicted pwHash was not zeroed: %x", u2Entry.key.pwHash)
	}

	// u1, u3, u4 must still hit the cache.
	if cache.GetOrDerive([]byte("u1"), []byte("p1")) != k1 ||
		cache.GetOrDerive([]byte("u3"), []byte("p3")) != k3 ||
		cache.GetOrDerive([]byte("u4"), []byte("p4")) != k4 {
		t.Fatal("retained cache entry returned wrong key")
	}
	if deriveCalls.Load() != 4 {
		t.Fatalf("retained entries triggered derivation: calls=%d, want 4", deriveCalls.Load())
	}

	// u2 must be re-derived.
	if got := cache.GetOrDerive([]byte("u2"), []byte("p2")); got != k2 {
		t.Fatalf("re-derived u2 key mismatch: got %x, want %x", got, k2)
	}
	if deriveCalls.Load() != 5 {
		t.Fatalf("evicted u2 did not trigger re-derivation: calls=%d, want 5", deriveCalls.Load())
	}

	// Verify default capacity is 256.
	defaultCache := newMasterKeyCacheV4(0, fakeDerive)
	for i := 0; i < DefaultMasterKeyCacheCapacityV4+10; i++ {
		defaultCache.GetOrDerive([]byte(fmt.Sprintf("user-%d", i)), []byte("pass"))
	}
	if defaultCache.Len() != DefaultMasterKeyCacheCapacityV4 {
		t.Fatalf("default cache len = %d, want %d", defaultCache.Len(), DefaultMasterKeyCacheCapacityV4)
	}
}

func TestMasterKeyCacheV4InflightDeduplication(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var userACalls atomic.Int32
	var userBCalls atomic.Int32

	cache := newMasterKeyCacheV4(16, func(username, password []byte) [MasterKeySizeV4]byte {
		if string(username) == "userA" {
			if userACalls.Add(1) == 1 {
				close(started)
			}
			<-release
		} else {
			userBCalls.Add(1)
		}
		h := sha256.New()
		h.Write(username)
		h.Write([]byte{0})
		h.Write(password)
		var mk [MasterKeySizeV4]byte
		copy(mk[:], h.Sum(nil))
		return mk
	})

	const workers = 32
	var waitersReady sync.WaitGroup
	waitersReady.Add(workers - 1)
	cache.onWait = func() {
		waitersReady.Done()
	}

	results := make([][MasterKeySizeV4]byte, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			results[i] = cache.GetOrDerive([]byte("userA"), []byte("secretA"))
		}()
	}

	// Wait until the single in-flight userA derivation has begun and all
	// sibling workers have deterministically entered the waiter path.
	<-started
	waitersReady.Wait()

	// An independent key (userB) must NOT be blocked by userA's in-flight derivation.
	mkB := cache.GetOrDerive([]byte("userB"), []byte("secretB"))
	if userBCalls.Load() != 1 {
		t.Fatalf("userB derive calls = %d, want 1", userBCalls.Load())
	}
	var zero [MasterKeySizeV4]byte
	if mkB == zero {
		t.Fatal("userB derived zero key")
	}

	close(release)
	wg.Wait()

	if userACalls.Load() != 1 {
		t.Fatalf("concurrent userA derive calls = %d, want 1", userACalls.Load())
	}
	for i := 1; i < workers; i++ {
		if results[i] != results[0] {
			t.Fatalf("worker %d received %x, want %x", i, results[i], results[0])
		}
	}
}

func TestMasterKeyCacheV4OversizedUsernamePanics(t *testing.T) {
	var deriveCalls atomic.Int32
	cache := newMasterKeyCacheV4(8, func(username, password []byte) [MasterKeySizeV4]byte {
		deriveCalls.Add(1)
		return [MasterKeySizeV4]byte{}
	})

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		cache.GetOrDerive(make([]byte, 65536), []byte("pw"))
	}()
	if !panicked {
		t.Fatal("GetOrDerive() did not panic for 65536-byte username")
	}
	if deriveCalls.Load() != 0 {
		t.Fatalf("deriveCalls = %d, want 0", deriveCalls.Load())
	}
	if cache.Len() != 0 || len(cache.inflight) != 0 {
		t.Fatalf("cache polluted after oversized username: len=%d inflight=%d", cache.Len(), len(cache.inflight))
	}
}

func TestDeriveMasterKeyCachedV4(t *testing.T) {
	user := []byte("cached-user-v4")
	pass := []byte("cached-pass-v4-strong")
	want := DeriveMasterKeyV4(user, pass)

	got1 := DeriveMasterKeyCachedV4(user, pass)
	if got1 != want {
		t.Fatalf("first DeriveMasterKeyCachedV4() = %x, want %x", got1, want)
	}
	got2 := DeriveMasterKeyCachedV4(user, pass)
	if got2 != want {
		t.Fatalf("second DeriveMasterKeyCachedV4() = %x, want %x", got2, want)
	}
}

func BenchmarkDeriveMasterKeyV4(b *testing.B) {
	user := []byte("benchmark-user")
	pass := []byte("xK9mP2vQ8nL4wR7tY1zA5b")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = DeriveMasterKeyV4(user, pass)
	}
}

func BenchmarkDeriveMasterKeyCachedV4Hit(b *testing.B) {
	user := []byte("benchmark-cached-user")
	pass := []byte("xK9mP2vQ8nL4wR7tY1zA5b")
	_ = DeriveMasterKeyCachedV4(user, pass)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = DeriveMasterKeyCachedV4(user, pass)
	}
}

// referenceHKDFExtract computes RFC 5869 HKDF-Extract directly with HMAC-SHA256.
func referenceHKDFExtract(salt, ikm []byte) [32]byte {
	if salt == nil {
		salt = make([]byte, 32)
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

// referenceHKDFExpand computes RFC 5869 HKDF-Expand for L <= 64 directly
// with HMAC-SHA256.
func referenceHKDFExpand(prk [32]byte, info []byte, length int) []byte {
	out := make([]byte, 0, length)
	var prev []byte
	for counter := byte(1); len(out) < length; counter++ {
		mac := hmac.New(sha256.New, prk[:])
		mac.Write(prev)
		mac.Write(info)
		mac.Write([]byte{counter})
		prev = mac.Sum(nil)
		out = append(out, prev...)
	}
	return out[:length]
}

func referenceHKDF32(ikm, salt, info []byte) [32]byte {
	prk := referenceHKDFExtract(salt, ikm)
	var out [32]byte
	copy(out[:], referenceHKDFExpand(prk, info, 32))
	return out
}

func TestStage2StaticAndEpochKeysV4(t *testing.T) {
	masterKey := DeriveMasterKeyV4([]byte("alice"), []byte("correct-horse-battery-staple"))
	staticKeys := DeriveUserStaticKeysV4(masterKey)

	wantHint := referenceHKDF32(masterKey[:], nil, []byte("mieru-v4-user-hint"))
	wantMaskSeed := referenceHKDF32(wantHint[:], nil, []byte("mieru-v4-nonce-masks"))
	wantEpochBase := referenceHKDF32(masterKey[:], nil, []byte("mieru-v4-epoch-base"))

	if staticKeys.UserHintKey != wantHint {
		t.Fatalf("UserHintKey = %x, want %x", staticKeys.UserHintKey, wantHint)
	}
	if got := hex.EncodeToString(staticKeys.UserHintKey[:]); got != "a8a1e20e0a58b3c8fa46ca11654bdd316ffe9a4dd6ba6ffc24e0d92b35f6020a" {
		t.Fatalf("UserHintKey KAT = %s", got)
	}
	if staticKeys.NonceMaskSeed != wantMaskSeed {
		t.Fatalf("NonceMaskSeed = %x, want %x", staticKeys.NonceMaskSeed, wantMaskSeed)
	}
	if got := hex.EncodeToString(staticKeys.NonceMaskSeed[:]); got != "c425f0871ccbf0561551932795d4ab40ad8e8fef09d7cdccb7be3711ee275ab0" {
		t.Fatalf("NonceMaskSeed KAT = %s", got)
	}
	if staticKeys.EpochBaseKey != wantEpochBase {
		t.Fatalf("EpochBaseKey = %x, want %x", staticKeys.EpochBaseKey, wantEpochBase)
	}
	if got := hex.EncodeToString(staticKeys.EpochBaseKey[:]); got != "0d13b1b6181caa0bdd0afd3cf9c8dc3b8245714c3f10594eb623f95a5ee512e5" {
		t.Fatalf("EpochBaseKey KAT = %s", got)
	}

	// Verify nonce masks, Mask indexing, and frozen KAT digests.
	wantUserMaskKAT := map[uint8]string{
		WireMode32: "5ab2885e051d469320435993c54b31cf23a6a17ab3c072ffe7fa986be685477e",
		WireMode40: "4c71d0b0c8cbd3d52ca3cfe10a5596080ec8ef9b9e1fd4703579a91936275532",
		WireMode48: "8b84416bd5030935f0f233b8bf65bb2eecca33a47a063550805557e8389ebef8",
	}
	for _, m := range []uint8{WireMode32, WireMode40, WireMode48} {
		var nonce [12]byte
		nonce[11] = m
		wantMasks := SampleWeightMasks256(wantMaskSeed, nonce, 8*(int(m)+3))
		var gotMasks [256]uint64
		for idx := 0; idx < 256; idx++ {
			v, ok := staticKeys.UserNonceMasks.Mask(m, uint8(idx))
			if !ok {
				t.Fatalf("UserNonceMasks.Mask(%d, %d) returned ok=false", m, idx)
			}
			gotMasks[idx] = v
		}
		if gotMasks != wantMasks {
			t.Fatalf("UserNonceMasks mode %d mismatch", m)
		}
		if gotDigest := maskTableSHA256Hex(gotMasks); gotDigest != wantUserMaskKAT[m] {
			t.Fatalf("UserNonceMasks mode %d sha256 = %s, want %s", m, gotDigest, wantUserMaskKAT[m])
		}
	}
	if _, ok := staticKeys.UserNonceMasks.Mask(WireModeOff, 0); ok {
		t.Fatal("UserNonceMasks.Mask returned ok=true for WireModeOff")
	}
	if _, ok := staticKeys.UserNonceMasks.Mask(4, 0); ok {
		t.Fatal("UserNonceMasks.Mask returned ok=true for invalid wireMode 4")
	}
	if _, ok := staticKeys.UserNonceMasks.Mask(WireModeASCII, 0); ok {
		t.Fatal("UserNonceMasks.Mask returned ok=true for WireModeASCII")
	}
	if _, ok := (*UserNonceMasksV4)(nil).Mask(WireMode32, 0); ok {
		t.Fatal("nil UserNonceMasks.Mask returned ok=true")
	}

	// Verify EpochIndexV4 and DeriveEpochKeyV4.
	if got := EpochIndexV4(-10); got != 0 {
		t.Fatalf("EpochIndexV4(-10) = %d, want 0", got)
	}
	if got := EpochIndexV4(0); got != 0 {
		t.Fatalf("EpochIndexV4(0) = %d, want 0", got)
	}
	if got := EpochIndexV4(119); got != 0 {
		t.Fatalf("EpochIndexV4(119) = %d, want 0", got)
	}
	if got := EpochIndexV4(120); got != 1 {
		t.Fatalf("EpochIndexV4(120) = %d, want 1", got)
	}
	const unixSec = int64(1735689600) // 2025-01-01T00:00:00Z
	epoch := EpochIndexV4(unixSec)
	if epoch != 14464080 {
		t.Fatalf("EpochIndexV4(%d) = %d, want 14464080", unixSec, epoch)
	}

	var epochSalt [8]byte
	binary.BigEndian.PutUint64(epochSalt[:], epoch)
	wantEpochKey := referenceHKDF32(wantEpochBase[:], epochSalt[:], []byte("mieru-v4-epoch"))
	gotEpochKey := DeriveEpochKeyV4(staticKeys.EpochBaseKey, epoch)
	if gotEpochKey != wantEpochKey {
		t.Fatalf("DeriveEpochKeyV4() = %x, want %x", gotEpochKey, wantEpochKey)
	}
	if got := hex.EncodeToString(gotEpochKey[:]); got != "3ccbd35162a47762f0757206a00a3f073b4b0350ee50e6c838e25e091379bad7" {
		t.Fatalf("DeriveEpochKeyV4() KAT = %s", got)
	}

	// Verify Zero() scrubs all fields.
	staticKeys.Zero()
	var zero32 [32]byte
	var zeroMasks UserNonceMasksV4
	if staticKeys.UserHintKey != zero32 ||
		staticKeys.NonceMaskSeed != zero32 ||
		staticKeys.EpochBaseKey != zero32 ||
		staticKeys.UserNonceMasks != zeroMasks {
		t.Fatal("UserStaticKeysV4.Zero() left non-zero data")
	}
}

func TestStage4KeyScheduleV4VectorsAndPeerAgreement(t *testing.T) {
	// Deterministic inputs for reproducible cross-check against direct RFC 5869/HMAC/SHA-256 formulas.
	masterKey := DeriveMasterKeyV4([]byte("alice"), []byte("correct-horse-battery-staple"))
	staticKeys := DeriveUserStaticKeysV4(masterKey)
	epochKey := DeriveEpochKeyV4(staticKeys.EpochBaseKey, EpochIndexV4(1735689600))

	var clientWireNonce [24]byte
	for i := range clientWireNonce {
		clientWireNonce[i] = byte(0x10 + i)
	}
	var clientHelloTag [16]byte
	for i := range clientHelloTag {
		clientHelloTag[i] = byte(0xA0 + i)
	}
	var serverWireNonce [16]byte
	for i := range serverWireNonce {
		serverWireNonce[i] = byte(0x50 + i)
	}
	const connID uint64 = 0x0102030405060708
	const ticketKeyID uint32 = 0x11223344

	// RFC 7748 keypairs for client, server ephemeral, and server rotating ticket.
	clientPriv := mustDecodeHex32(t, "77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a")
	clientPub, err := X25519PublicKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}
	serverPriv := mustDecodeHex32(t, "5dab087e624a8a4b79e17f8b83800ee66f3bb1292618b6fd1c2f8b27ff88e0eb")
	serverPub, err := X25519PublicKey(serverPriv)
	if err != nil {
		t.Fatal(err)
	}
	ticketPriv := mustDecodeHex32(t, "4b66e9d4d1b4673c5ad22691957d6af5c11b6421e0ea01d42ca4169e7918ba0d")
	ticketPub, err := X25519PublicKey(ticketPriv)
	if err != nil {
		t.Fatal(err)
	}

	checkKAT32 := func(name string, got [32]byte, wantHex string) {
		t.Helper()
		if gotHex := hex.EncodeToString(got[:]); gotHex != wantHex {
			t.Fatalf("%s KAT = %s, want %s", name, gotHex, wantHex)
		}
	}

	// 1. Flight-1 keys for both TCP and UDP across all valid wire modes.
	for _, transport := range []uint8{TransportTCPV4, TransportUDPV4} {
		for _, mode := range []uint8{WireModeOff, WireMode32, WireMode40, WireMode48, WireModeASCII} {
			gotHS, gotArmor := DeriveFlight1KeysV4(epochKey, clientWireNonce, transport, mode)
			refPRK := referenceHKDFExtract(clientWireNonce[:], epochKey[:])
			refInfo := append([]byte("mieru-v4-hs-c2s"), transport, mode)
			refOut := referenceHKDFExpand(refPRK, refInfo, 64)
			var wantHS, wantArmor [32]byte
			copy(wantHS[:], refOut[:32])
			copy(wantArmor[:], refOut[32:64])
			if gotHS != wantHS || gotArmor != wantArmor {
				t.Fatalf("Flight-1 keys mismatch (transport=%d mode=%d)", transport, mode)
			}
			if transport == TransportTCPV4 && mode == WireMode48 {
				checkKAT32("hsC2SKey(TCP,Mode48)", gotHS, "6787a1455e47bf53dd976e0e50e57346c32cf059a790350f4b5e6d44ce361881")
				checkKAT32("hsArmorC2SKey(TCP,Mode48)", gotArmor, "83eabffe7641122f2e1d03211eb32ef20c8c9038cb4557713c2bd886649139f5")
			}
		}
	}

	// 2. 0-RTT EarlyData key: client and server must agree & match reference.
	wantEarlyKAT := map[uint8]string{
		TransportTCPV4: "6d4f4e49f5e282d804737bcd4e98c3ea8ed546b8179af35fb4ee6a4b582b225f",
		TransportUDPV4: "675b78d89d659cfe99f2e66d42c6bc6904f601ae3a6b0a3119cc33890f46b94f",
	}
	for _, transport := range []uint8{TransportTCPV4, TransportUDPV4} {
		clientEarly, err := DeriveEarlyDataKeyV4(epochKey, clientPriv, ticketPub, clientWireNonce, clientHelloTag, transport)
		if err != nil {
			t.Fatalf("client DeriveEarlyDataKeyV4 failed: %v", err)
		}
		serverEarly, err := DeriveEarlyDataKeyV4(epochKey, ticketPriv, clientPub, clientWireNonce, clientHelloTag, transport)
		if err != nil {
			t.Fatalf("server DeriveEarlyDataKeyV4 failed: %v", err)
		}
		if clientEarly != serverEarly {
			t.Fatalf("0-RTT earlyC2SKey mismatch: client=%x server=%x", clientEarly, serverEarly)
		}
		checkKAT32(fmt.Sprintf("earlyC2SKey(transport=%d)", transport), clientEarly, wantEarlyKAT[transport])

		z0, err := X25519DH(clientPriv, ticketPub)
		if err != nil {
			t.Fatal(err)
		}
		refIKM := make([]byte, 0, 72)
		refIKM = append(refIKM, z0[:]...)
		refIKM = append(refIKM, clientWireNonce[:]...)
		refIKM = append(refIKM, clientHelloTag[:]...)
		refEarlyPRK := referenceHKDFExtract(epochKey[:], refIKM)
		var wantEarly [32]byte
		copy(wantEarly[:], referenceHKDFExpand(refEarlyPRK, append([]byte("mieru-v4-0rtt-aead"), transport), 32))
		if clientEarly != wantEarly {
			t.Fatalf("earlyC2SKey = %x, want %x", clientEarly, wantEarly)
		}
	}

	// Low-order peer key in 0-RTT must be rejected.
	if _, err := DeriveEarlyDataKeyV4(epochKey, clientPriv, [32]byte{}, clientWireNonce, clientHelloTag, TransportTCPV4); err == nil {
		t.Fatal("DeriveEarlyDataKeyV4 accepted all-zero peer public key")
	}

	// 3. TCP transcript hash, ServerHello keys, maskedServerEphPub, and TCP session keys.
	transcriptHashTCP := ComputeTCPTranscriptHashV4(clientWireNonce, clientHelloTag, serverWireNonce, connID, clientPub, serverPub)
	{
		h := sha256.New()
		h.Write([]byte("mieru-v4-th-tcp\x00"))
		h.Write(clientWireNonce[:])
		h.Write(clientHelloTag[:])
		h.Write(serverWireNonce[:])
		var cid [8]byte
		binary.BigEndian.PutUint64(cid[:], connID)
		h.Write(cid[:])
		h.Write(clientPub[:])
		h.Write(serverPub[:])
		var wantTranscriptHash [32]byte
		copy(wantTranscriptHash[:], h.Sum(nil))
		if transcriptHashTCP != wantTranscriptHash {
			t.Fatalf("TCP transcript hash = %x, want %x", transcriptHashTCP, wantTranscriptHash)
		}
	}
	checkKAT32("transcriptHashTCP", transcriptHashTCP, "f22a6113b54c5fa4aa3a673e2a77f43db0f7fadf5b8c5082596883dca3c0725a")

	// ServerHello serverHeadPadLen, armorKey, maskedServerEphPub.
	headPadTCP := DeriveServerHelloHeadPadLenV4(epochKey, TransportTCPV4, WireMode48, connID, clientPub, serverWireNonce)
	{
		mac := hmac.New(sha256.New, epochKey[:])
		mac.Write([]byte("mieru-v4-sh-nonce"))
		mac.Write([]byte{TransportTCPV4, WireMode48})
		var cid [8]byte
		binary.BigEndian.PutUint64(cid[:], connID)
		mac.Write(cid[:])
		mac.Write(clientPub[:])
		mac.Write(serverWireNonce[:])
		wantHeadPad := int(mac.Sum(nil)[0])
		if headPadTCP != wantHeadPad || headPadTCP != 17 {
			t.Fatalf("TCP serverHeadPadLen = %d, want %d (KAT 17)", headPadTCP, wantHeadPad)
		}
	}
	headPadUDP := DeriveServerHelloHeadPadLenV4(epochKey, TransportUDPV4, WireMode48, connID, clientPub, serverWireNonce)
	{
		mac := hmac.New(sha256.New, epochKey[:])
		mac.Write([]byte("mieru-v4-sh-nonce"))
		mac.Write([]byte{TransportUDPV4, WireMode48})
		var cid [8]byte
		binary.BigEndian.PutUint64(cid[:], connID)
		mac.Write(cid[:])
		mac.Write(clientPub[:])
		mac.Write(serverWireNonce[:])
		wantHeadPad := int(mac.Sum(nil)[0] & 0x3F)
		if headPadUDP != wantHeadPad || headPadUDP != 34 {
			t.Fatalf("UDP serverHeadPadLen = %d, want %d (KAT 34)", headPadUDP, wantHeadPad)
		}
	}

	hsArmorS2C := DeriveServerHelloArmorKeyV4(epochKey, TransportTCPV4, connID, clientPub, serverWireNonce)
	{
		info := make([]byte, 0, 58)
		info = append(info, "mieru-v4-sh-armor"...)
		info = append(info, TransportTCPV4)
		info = binary.BigEndian.AppendUint64(info, connID)
		info = append(info, clientPub[:]...)
		wantArmorS2C := referenceHKDF32(epochKey[:], serverWireNonce[:], info)
		if hsArmorS2C != wantArmorS2C {
			t.Fatalf("hsArmorS2CKey = %x, want %x", hsArmorS2C, wantArmorS2C)
		}
	}
	checkKAT32("hsArmorS2CKey", hsArmorS2C, "6734332448ec08c42fe720be42a54bedc842ea2952c0f0bb4e18759eaf957ab1")

	maskedPub := MaskServerEphPubV4(hsArmorS2C, serverPub)
	if maskedPub == serverPub {
		t.Fatal("MaskServerEphPubV4 did not mask serverPub")
	}
	// Cross-check against direct ChaCha20 nonce=[0x00000002 || uint64_be(0)].
	{
		c, err := chacha20.NewUnauthenticatedCipher(hsArmorS2C[:], []byte{0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0})
		if err != nil {
			t.Fatal(err)
		}
		var wantMasked [32]byte
		c.XORKeyStream(wantMasked[:], serverPub[:])
		if maskedPub != wantMasked {
			t.Fatalf("MaskServerEphPubV4 = %x, want %x", maskedPub, wantMasked)
		}
	}
	checkKAT32("maskedServerEphPub", maskedPub, "0cc9be387e63a028e0689713c3445e8e5b2b6ba985131e6363fbea0315f0438b")
	if unmasked := MaskServerEphPubV4(hsArmorS2C, maskedPub); unmasked != serverPub {
		t.Fatalf("unmasked serverPub = %x, want %x", unmasked, serverPub)
	}

	// Client & server TCP handshake key agreement.
	clientServerHelloPRKTCP, clientTCPKeys, err := DeriveHandshakeKeysV4(epochKey, clientPriv, serverPub, transcriptHashTCP, TransportTCPV4)
	if err != nil {
		t.Fatal(err)
	}
	serverServerHelloPRKTCP, serverTCPKeys, err := DeriveHandshakeKeysV4(epochKey, serverPriv, clientPub, transcriptHashTCP, TransportTCPV4)
	if err != nil {
		t.Fatal(err)
	}
	if clientServerHelloPRKTCP != serverServerHelloPRKTCP || clientTCPKeys != serverTCPKeys {
		t.Fatal("TCP handshake key agreement failed between client and server")
	}
	var zero32 [32]byte
	if clientTCPKeys.PktNumKeyC2S != zero32 || clientTCPKeys.PktNumKeyS2C != zero32 || clientTCPKeys.RoamKey != zero32 {
		t.Fatal("TCP SessionKeysV4 populated UDP-only keys")
	}

	// Cross-check serverHelloPRK, hsS2CKey, and TCP data-plane keys against direct reference.
	zShared, err := X25519DH(clientPriv, serverPub)
	if err != nil {
		t.Fatal(err)
	}
	refMasterPRK := referenceHKDFExtract(epochKey[:], zShared[:])
	if gotPRK := DeriveMasterPRKV4(epochKey, zShared); gotPRK != refMasterPRK {
		t.Fatalf("DeriveMasterPRKV4 = %x, want %x", gotPRK, refMasterPRK)
	}
	var wantServerHelloPRK [32]byte
	copy(wantServerHelloPRK[:], referenceHKDFExpand(refMasterPRK, append([]byte("mieru-v4-sh-prk"), transcriptHashTCP[:]...), 32))
	if clientServerHelloPRKTCP != wantServerHelloPRK {
		t.Fatalf("serverHelloPRK = %x, want %x", clientServerHelloPRKTCP, wantServerHelloPRK)
	}
	checkKAT32("serverHelloPRK(TCP)", clientServerHelloPRKTCP, "a1def382f42cfa8502bf393f8799ae643e90e55ce902daf999fae79b104cabd8")
	gotHSS2C := DeriveServerHelloAEADKeyV4(clientServerHelloPRKTCP, serverWireNonce)
	wantHSS2C := referenceHKDF32(wantServerHelloPRK[:], serverWireNonce[:], []byte("mieru-v4-sh-aead"))
	if gotHSS2C != wantHSS2C {
		t.Fatalf("hsS2CKey = %x, want %x", gotHSS2C, wantHSS2C)
	}
	checkKAT32("hsS2CKey(TCP)", gotHSS2C, "c234887556c2e2724bb644a3b55c60762798895cd8a675a86f258581573f9fb0")

	checkExpand := func(name string, got [32]byte, prk, transcriptHash [32]byte, label string) {
		t.Helper()
		var want [32]byte
		copy(want[:], referenceHKDFExpand(prk, append([]byte(label), transcriptHash[:]...), 32))
		if got != want {
			t.Fatalf("%s = %x, want %x", name, got, want)
		}
	}
	checkExpand("AppC2SKey", clientTCPKeys.AppC2SKey, refMasterPRK, transcriptHashTCP, "mieru-v4-app-c2s")
	checkExpand("AppS2CKey", clientTCPKeys.AppS2CKey, refMasterPRK, transcriptHashTCP, "mieru-v4-app-s2c")
	checkExpand("ArmorC2SKey", clientTCPKeys.ArmorC2SKey, refMasterPRK, transcriptHashTCP, "mieru-v4-armor-c2s")
	checkExpand("ArmorS2CKey", clientTCPKeys.ArmorS2CKey, refMasterPRK, transcriptHashTCP, "mieru-v4-armor-s2c")
	checkKAT32("TCP AppC2SKey", clientTCPKeys.AppC2SKey, "edfa25d333487e85dc991432ddfec58db10d2c6f2a6c237c1f92117a648301b5")
	checkKAT32("TCP AppS2CKey", clientTCPKeys.AppS2CKey, "deeaf23f297a98ffed6a8bc474f49551b2a5536f82387f449b6deafd1399d3f9")
	checkKAT32("TCP ArmorC2SKey", clientTCPKeys.ArmorC2SKey, "8bef0d784fb6706e3a5e4392668b33b7795fceed4e96d3090ea5f6492a98219d")
	checkKAT32("TCP ArmorS2CKey", clientTCPKeys.ArmorS2CKey, "6ef6383099e0cc34ad62c47ff272695690adf1613e4839733c3298db46192ea6")

	// 4. UDP transcript hash (must mask outerTailLen bits 5..7 so retransmissions produce identical transcript hash).
	transcriptHashUDPAttempt1 := ComputeUDPTranscriptHashV4(WireModeASCII, 0x01|(3<<5), connID, ticketKeyID, clientPub, serverPub)
	transcriptHashUDPAttempt2 := ComputeUDPTranscriptHashV4(WireModeASCII, 0x01|(7<<5), connID, ticketKeyID, clientPub, serverPub)
	if transcriptHashUDPAttempt1 != transcriptHashUDPAttempt2 {
		t.Fatalf("UDP transcript hash varied with outerTailLen: %x != %x", transcriptHashUDPAttempt1, transcriptHashUDPAttempt2)
	}
	{
		h := sha256.New()
		h.Write([]byte("mieru-v4-th-udp\x00"))
		h.Write([]byte{VersionV4, HandshakeTypeUDPV4, WireModeASCII, 0x01})
		var buf12 [12]byte
		binary.BigEndian.PutUint64(buf12[0:8], connID)
		binary.BigEndian.PutUint32(buf12[8:12], ticketKeyID)
		h.Write(buf12[:])
		h.Write(clientPub[:])
		h.Write(serverPub[:])
		var wantTranscriptHash [32]byte
		copy(wantTranscriptHash[:], h.Sum(nil))
		if transcriptHashUDPAttempt1 != wantTranscriptHash {
			t.Fatalf("UDP transcript hash = %x, want %x", transcriptHashUDPAttempt1, wantTranscriptHash)
		}
	}
	checkKAT32("transcriptHashUDP", transcriptHashUDPAttempt1, "6f0c0256585b00353bc6e4d11d6a67ae26e2011375c96877f8d887bd0680f74e")

	clientServerHelloPRKUDP, clientUDPKeys, err := DeriveHandshakeKeysV4(epochKey, clientPriv, serverPub, transcriptHashUDPAttempt1, TransportUDPV4)
	if err != nil {
		t.Fatal(err)
	}
	serverServerHelloPRKUDP, serverUDPKeys, err := DeriveHandshakeKeysV4(epochKey, serverPriv, clientPub, transcriptHashUDPAttempt1, TransportUDPV4)
	if err != nil {
		t.Fatal(err)
	}
	if clientServerHelloPRKUDP != serverServerHelloPRKUDP || clientUDPKeys != serverUDPKeys {
		t.Fatal("UDP handshake key agreement failed")
	}
	checkKAT32("serverHelloPRK(UDP)", clientServerHelloPRKUDP, "26d5b747f89cb3a9ecdf287d2627947fccc2788d76f89a28ec973535a06a5488")
	checkExpand("UDP AppC2SKey", clientUDPKeys.AppC2SKey, refMasterPRK, transcriptHashUDPAttempt1, "mieru-v4-app-c2s")
	checkExpand("UDP AppS2CKey", clientUDPKeys.AppS2CKey, refMasterPRK, transcriptHashUDPAttempt1, "mieru-v4-app-s2c")
	checkExpand("UDP ArmorC2SKey", clientUDPKeys.ArmorC2SKey, refMasterPRK, transcriptHashUDPAttempt1, "mieru-v4-armor-c2s")
	checkExpand("UDP ArmorS2CKey", clientUDPKeys.ArmorS2CKey, refMasterPRK, transcriptHashUDPAttempt1, "mieru-v4-armor-s2c")
	checkExpand("UDP PktNumKeyC2S", clientUDPKeys.PktNumKeyC2S, refMasterPRK, transcriptHashUDPAttempt1, "mieru-v4-hp-c2s")
	checkExpand("UDP PktNumKeyS2C", clientUDPKeys.PktNumKeyS2C, refMasterPRK, transcriptHashUDPAttempt1, "mieru-v4-hp-s2c")
	checkExpand("UDP RoamKey", clientUDPKeys.RoamKey, refMasterPRK, transcriptHashUDPAttempt1, "mieru-v4-roam")
	checkKAT32("UDP AppC2SKey", clientUDPKeys.AppC2SKey, "033a820c08b2d3b6a1890a279a23b7c8ccef53b4ea3434f4f3397ea04f683bbc")
	checkKAT32("UDP AppS2CKey", clientUDPKeys.AppS2CKey, "2f2fa74abdbad2aab01c835bd21b51e3193680ad8bca6c908abf47abc9be96a9")
	checkKAT32("UDP ArmorC2SKey", clientUDPKeys.ArmorC2SKey, "7c24b31f9d888a25d43af11588a2298fd4cb35293747de56536fbfa8b0f3931c")
	checkKAT32("UDP ArmorS2CKey", clientUDPKeys.ArmorS2CKey, "1af628982e8c94871061f665e1c22e020a1a40083d8e2afe24d652beeef45c9b")
	checkKAT32("UDP PktNumKeyC2S", clientUDPKeys.PktNumKeyC2S, "4a589c0d5d777cee7c27e9ea7f64c35709bd070c26c1db0c59eb9461b615da13")
	checkKAT32("UDP PktNumKeyS2C", clientUDPKeys.PktNumKeyS2C, "a9f9d06a408b754830d2fb530016c1454f3da057a6ebf0d0c0769d56f271397b")
	checkKAT32("UDP RoamKey", clientUDPKeys.RoamKey, "a202a7c24e5caa81671bf06f8b1a0c160b1460676087d33ca2990d90fc48919e")

	// All 7 UDP keys must be pairwise distinct.
	udpKeyList := [][32]byte{
		clientUDPKeys.AppC2SKey,
		clientUDPKeys.AppS2CKey,
		clientUDPKeys.ArmorC2SKey,
		clientUDPKeys.ArmorS2CKey,
		clientUDPKeys.PktNumKeyC2S,
		clientUDPKeys.PktNumKeyS2C,
		clientUDPKeys.RoamKey,
	}
	for i := 0; i < len(udpKeyList); i++ {
		if udpKeyList[i] == zero32 {
			t.Fatalf("UDP key %d is all-zero", i)
		}
		for j := i + 1; j < len(udpKeyList); j++ {
			if udpKeyList[i] == udpKeyList[j] {
				t.Fatalf("UDP keys %d and %d collided", i, j)
			}
		}
	}

	// Verify SessionKeysV4.Zero().
	clientUDPKeys.Zero()
	if clientUDPKeys != (SessionKeysV4{}) {
		t.Fatal("SessionKeysV4.Zero() left non-zero data")
	}

	// 5. TCP 2^24 Ratchet & Mode-5 ASCII lineKey derivation/ratchet.
	nextApp, nextArmor := RatchetTCPKeysV4(clientTCPKeys.AppC2SKey, clientTCPKeys.ArmorC2SKey)
	wantNextApp := referenceHKDF32(clientTCPKeys.AppC2SKey[:], nil, []byte("mieru-v4-rekey"))
	wantNextArmor := referenceHKDF32(clientTCPKeys.ArmorC2SKey[:], nil, []byte("mieru-v4-rekey"))
	if nextApp != wantNextApp || nextArmor != wantNextArmor {
		t.Fatalf("RatchetTCPKeysV4 mismatch")
	}
	if nextApp == clientTCPKeys.AppC2SKey || nextArmor == clientTCPKeys.ArmorC2SKey {
		t.Fatal("RatchetTCPKeysV4 did not advance keys")
	}
	checkKAT32("RatchetTCPKeysV4 nextApp", nextApp, "7c32c452ecc0cafab445cd2f4da3fb17472b55700b8f9fa69f62c149a76e8ff4")
	checkKAT32("RatchetTCPKeysV4 nextArmor", nextArmor, "968d4fdc1675473c66bd5c187459d51be21d9f6f1abf5ba503d81aab4dc14b3d")

	var prefix16 [16]byte
	copy(prefix16[:], clientWireNonce[:16])
	lineKey := DeriveASCIILineKeyV4(hsArmorS2C, prefix16)
	{
		mac := hmac.New(sha256.New, hsArmorS2C[:])
		mac.Write([]byte("mieru-v4-ascii-lines\x00"))
		mac.Write(prefix16[:])
		var wantLine [32]byte
		copy(wantLine[:], mac.Sum(nil))
		if lineKey != wantLine {
			t.Fatalf("DeriveASCIILineKeyV4 = %x, want %x", lineKey, wantLine)
		}
	}
	checkKAT32("DeriveASCIILineKeyV4", lineKey, "af9f0f272ade43137ec9969219b386d74d3fd8f6c188da8623f0d9750a1961dc")
	nextLineKey := RatchetASCIILineKeyV4(nextArmor, lineKey)
	{
		mac := hmac.New(sha256.New, nextArmor[:])
		mac.Write([]byte("mieru-v4-ascii-rekey\x00"))
		mac.Write(lineKey[:])
		var wantNextLine [32]byte
		copy(wantNextLine[:], mac.Sum(nil))
		if nextLineKey != wantNextLine {
			t.Fatalf("RatchetASCIILineKeyV4 = %x, want %x", nextLineKey, wantNextLine)
		}
	}
	checkKAT32("RatchetASCIILineKeyV4", nextLineKey, "6cbaa64062f30f5c6c868afeb7885be482da5f2c80bf4fd99975baf9990d2dff")
}

func TestDeriveHandshakeKeysV4RejectsLowOrderPeer(t *testing.T) {
	var epochKey, localPriv, transcriptHash [32]byte
	epochKey[0] = 1
	localPriv[0] = 2
	transcriptHash[0] = 3
	if _, _, err := DeriveHandshakeKeysV4(epochKey, localPriv, [32]byte{}, transcriptHash, TransportTCPV4); err == nil {
		t.Fatal("DeriveHandshakeKeysV4 accepted all-zero peer public key")
	}
}

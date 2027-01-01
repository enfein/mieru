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
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/enfein/mieru/v3/pkg/common"
	"github.com/enfein/mieru/v3/pkg/rng"
)

func TestTicketRingRotationExpiryAndZeroization(t *testing.T) {
	var clk common.Clock
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk.SetTime(start)

	ring, err := NewTicketRingWithClock(&clk)
	if err != nil {
		t.Fatalf("NewTicketRingWithClock failed: %v", err)
	}

	t0 := ring.Current()
	if t0.KeyID == 0 || t0.LifetimeSec != MaxTicketLifetimeSec {
		t.Fatalf("initial Current() = %+v, want non-zero KeyID and LifetimeSec=%d", t0, MaxTicketLifetimeSec)
	}
	var zero32 [32]byte
	if t0.PublicKey == zero32 {
		t.Fatal("initial ticket public key is all-zero")
	}
	if !ring.HasActiveTicket(t0.KeyID) || ring.HasActiveTicket(0) {
		t.Fatal("unexpected HasActiveTicket state after init")
	}

	// Capture pointer to slot0 so we can assert its privKey is zeroed upon eviction.
	ring.mu.RLock()
	slot0 := ring.curr
	ring.mu.RUnlock()
	if slot0.privKey == zero32 {
		t.Fatal("slot0 privKey unexpectedly zero before eviction")
	}

	// Advance 10 minutes: remaining lifetime should be 1200s (20m).
	clk.Advance(10 * time.Minute)
	if got := ring.Current(); got.KeyID != t0.KeyID || got.LifetimeSec != 1200 {
		t.Fatalf("Current() at +10m = %+v, want KeyID=%d LifetimeSec=1200", got, t0.KeyID)
	}

	// Advance another 5 minutes (+15m total) and rotate: t0 moves to prev, t1 becomes curr.
	clk.Advance(5 * time.Minute)
	t1, err := ring.Rotate()
	if err != nil {
		t.Fatalf("Rotate() #1 failed: %v", err)
	}
	expectedT1ID := t0.KeyID + 1
	if expectedT1ID == 0 {
		expectedT1ID = 1
	}
	if t1.KeyID != expectedT1ID || t1.LifetimeSec != MaxTicketLifetimeSec || t1.PublicKey == t0.PublicKey {
		t.Fatalf("Rotate() #1 returned %+v, want KeyID=%d distinct pubkey", t1, expectedT1ID)
	}
	if !ring.HasActiveTicket(t0.KeyID) || !ring.HasActiveTicket(t1.KeyID) {
		t.Fatal("both t0 (prev) and t1 (curr) must be active after first rotation")
	}

	// Verify 0-RTT key derivation succeeds for BOTH curr (t1) and prev (t0).
	clientPriv, clientPub, err := GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	var epochKey [32]byte
	var clientWireNonce [24]byte
	var clientHelloTag [16]byte
	rng.ReadBytes(epochKey[:])
	rng.ReadBytes(clientWireNonce[:])
	rng.ReadBytes(clientHelloTag[:])

	for _, ti := range []TicketInfo{t0, t1} {
		clientKey, err := DeriveEarlyDataKeyV4(epochKey, clientPriv, ti.PublicKey, clientWireNonce, clientHelloTag, TransportTCPV4)
		if err != nil {
			t.Fatalf("client DeriveEarlyDataKeyV4(keyID=%d) failed: %v", ti.KeyID, err)
		}
		serverKey, found, err := ring.DeriveEarlyDataKey(ti.KeyID, epochKey, clientPub, clientWireNonce, clientHelloTag, TransportTCPV4)
		if err != nil || !found {
			t.Fatalf("server DeriveEarlyDataKey(keyID=%d) found=%v err=%v", ti.KeyID, found, err)
		}
		if clientKey != serverKey {
			t.Fatalf("0-RTT key mismatch for keyID=%d: client=%x server=%x", ti.KeyID, clientKey, serverKey)
		}
	}

	// Active ticket with low-order client public key must report found=true and error.
	if _, found, err := ring.DeriveEarlyDataKey(t1.KeyID, epochKey, zero32, clientWireNonce, clientHelloTag, TransportUDPV4); !found || !errors.Is(err, ErrLowOrderX25519Point) {
		t.Fatalf("low-order client pubkey: found=%v err=%v, want found=true ErrLowOrderX25519Point", found, err)
	}

	// Unknown ticket ID must report found=false, err=nil.
	if _, found, err := ring.DeriveEarlyDataKey(t1.KeyID+99, epochKey, clientPub, clientWireNonce, clientHelloTag, TransportTCPV4); found || err != nil {
		t.Fatalf("unknown keyID: found=%v err=%v, want false/nil", found, err)
	}

	// Capture slot1 before rotating again.
	ring.mu.RLock()
	slot1 := ring.curr
	ring.mu.RUnlock()

	// Advance another 15 minutes (+30m total) and rotate: t0 is evicted & zeroed in RAM.
	clk.Advance(TicketRotationInterval)
	t2, err := ring.Rotate()
	if err != nil {
		t.Fatalf("Rotate() #2 failed: %v", err)
	}
	if slot0.privKey != zero32 || slot0.keyID != 0 {
		t.Fatalf("evicted slot0 was not zeroed in RAM: keyID=%d priv=%x", slot0.keyID, slot0.privKey)
	}
	if ring.HasActiveTicket(t0.KeyID) {
		t.Fatal("evicted t0 still reported active")
	}
	if !ring.HasActiveTicket(t1.KeyID) || !ring.HasActiveTicket(t2.KeyID) {
		t.Fatal("t1 and t2 must both be active after second rotation")
	}

	// Advance 16 minutes without rotating (+46m total): t1 (created at +15m, valid until +45m) has expired!
	clk.Advance(16 * time.Minute)
	if ring.HasActiveTicket(t1.KeyID) {
		t.Fatal("expired prev ticket t1 still reported active")
	}
	if _, found, err := ring.DeriveEarlyDataKey(t1.KeyID, epochKey, clientPub, clientWireNonce, clientHelloTag, TransportTCPV4); found || err != nil {
		t.Fatalf("expired prev ticket t1: found=%v err=%v, want false/nil", found, err)
	}
	if !ring.HasActiveTicket(t2.KeyID) {
		t.Fatal("unexpired curr ticket t2 reported inactive")
	}

	// Advance to 500ms before t2 expiry: Current() must not hand out a 0-second ticket.
	clk.Advance(13*time.Minute + 59*time.Second + 500*time.Millisecond)
	if got := ring.Current(); got != (TicketInfo{}) {
		t.Fatalf("sub-second remaining Current() = %+v, want zero TicketInfo", got)
	}

	// Advance past t2 expiry (+60m total): Current() returns zero TicketInfo.
	clk.Advance(1 * time.Minute)
	if got := ring.Current(); got != (TicketInfo{}) {
		t.Fatalf("expired Current() = %+v, want zero TicketInfo", got)
	}

	// Close() must explicitly zero both remaining slots.
	ring.mu.RLock()
	slot2 := ring.curr
	ring.mu.RUnlock()
	ring.Close()
	if slot1.privKey != zero32 || slot2.privKey != zero32 {
		t.Fatal("Close() did not zero remaining slot private keys")
	}
	if _, err := ring.Rotate(); err == nil {
		t.Fatal("Rotate() succeeded on closed TicketRing")
	}
}

func TestTicketRingKeyIDWrapSkipsZero(t *testing.T) {
	ring, err := NewTicketRing()
	if err != nil {
		t.Fatal(err)
	}
	defer ring.Close()

	ring.mu.Lock()
	ring.curr.keyID = math.MaxUint32
	ring.mu.Unlock()

	next, err := ring.Rotate()
	if err != nil {
		t.Fatalf("Rotate() failed: %v", err)
	}
	if next.KeyID != 1 {
		t.Fatalf("wrapped KeyID = %d, want 1 (skipping 0)", next.KeyID)
	}
}

func TestTicketRingConcurrentRotateAndDerive(t *testing.T) {
	ring, err := NewTicketRing()
	if err != nil {
		t.Fatal(err)
	}
	defer ring.Close()

	var epochKey [32]byte
	var clientWireNonce [24]byte
	var clientHelloTag [16]byte
	rng.ReadBytes(epochKey[:])
	rng.ReadBytes(clientWireNonce[:])
	rng.ReadBytes(clientHelloTag[:])
	_, clientPub, err := GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Rotator goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 32; i++ {
			if _, err := ring.Rotate(); err != nil {
				t.Errorf("Rotate() failed: %v", err)
				return
			}
		}
		close(stop)
	}()

	// Concurrent reader/DH workers.
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					cur := ring.Current()
					if cur.KeyID != 0 {
						_, _, err := ring.DeriveEarlyDataKey(cur.KeyID, epochKey, clientPub, clientWireNonce, clientHelloTag, TransportUDPV4)
						if err != nil {
							t.Errorf("DeriveEarlyDataKey failed: %v", err)
							return
						}
					}
				}
			}
		}()
	}

	wg.Wait()
}

func TestTicketCacheLifecycleAndConcurrency(t *testing.T) {
	var clk common.Clock
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk.SetTime(start)

	cache := NewTicketCacheWithClock(&clk)

	_, pub1, err := GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	_, pub2, err := GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}

	// Invalid entries must be ignored.
	cache.Put("", TicketInfo{KeyID: 1, LifetimeSec: 600, PublicKey: pub1})
	cache.Put("1.2.3.4:9000", TicketInfo{KeyID: 0, LifetimeSec: 600, PublicKey: pub1})
	cache.Put("1.2.3.4:9000", TicketInfo{KeyID: 1, LifetimeSec: 0, PublicKey: pub1})
	cache.Put("1.2.3.4:9000", TicketInfo{KeyID: 1, LifetimeSec: MaxTicketLifetimeSec + 1, PublicKey: pub1})
	cache.Put("1.2.3.4:9000", TicketInfo{KeyID: 1, LifetimeSec: 600, PublicKey: [32]byte{}})
	if cache.Len() != 0 {
		t.Fatalf("cache.Len() = %d after invalid Puts, want 0", cache.Len())
	}

	// Store two endpoints.
	cache.Put("tcp:1.2.3.4:9000", TicketInfo{KeyID: 10, LifetimeSec: 900, PublicKey: pub1})
	cache.Put("udp:1.2.3.4:9000", TicketInfo{KeyID: 20, LifetimeSec: 1800, PublicKey: pub2})
	if cache.Len() != 2 {
		t.Fatalf("cache.Len() = %d, want 2", cache.Len())
	}

	clk.Advance(300 * time.Second)
	got1, ok := cache.Get("tcp:1.2.3.4:9000")
	if !ok || got1.KeyID != 10 || got1.PublicKey != pub1 || got1.LifetimeSec != 600 {
		t.Fatalf("Get(tcp) at +300s = (%+v, %v), want KeyID=10 LifetimeSec=600", got1, ok)
	}

	// Invalidate with wrong keyID must not delete entry.
	cache.Invalidate("tcp:1.2.3.4:9000", 99)
	if _, ok := cache.Get("tcp:1.2.3.4:9000"); !ok {
		t.Fatal("Invalidate with non-matching keyID deleted entry")
	}
	// Invalidate with matching keyID must delete entry.
	cache.Invalidate("tcp:1.2.3.4:9000", 10)
	if _, ok := cache.Get("tcp:1.2.3.4:9000"); ok {
		t.Fatal("Invalidate with matching keyID did not delete entry")
	}

	// Advance past udp ticket expiry: Get must auto-evict.
	clk.Advance(1500 * time.Second)
	if _, ok := cache.Get("udp:1.2.3.4:9000"); ok {
		t.Fatal("expired ticket still returned by Get")
	}
	if cache.Len() != 0 {
		t.Fatalf("cache.Len() = %d after auto-eviction, want 0", cache.Len())
	}

	// Verify expired-entry pruning and earliest-expiring eviction at capacity.
	bounded := newTicketCache(&clk, 3)
	bounded.Put("ep-short", TicketInfo{KeyID: 1, LifetimeSec: 100, PublicKey: pub1})
	bounded.Put("ep-mid", TicketInfo{KeyID: 2, LifetimeSec: 200, PublicKey: pub1})
	bounded.Put("ep-long", TicketInfo{KeyID: 3, LifetimeSec: 300, PublicKey: pub1})
	if bounded.Len() != 3 {
		t.Fatalf("bounded.Len() = %d, want 3", bounded.Len())
	}
	// Updating an existing endpoint at capacity must not evict other entries.
	bounded.Put("ep-mid", TicketInfo{KeyID: 22, LifetimeSec: 250, PublicKey: pub2})
	if bounded.Len() != 3 {
		t.Fatalf("bounded.Len() after overwrite = %d, want 3", bounded.Len())
	}
	// Adding a new endpoint when all are unexpired must evict the earliest-expiring entry ("ep-short").
	bounded.Put("ep-new", TicketInfo{KeyID: 4, LifetimeSec: 400, PublicKey: pub2})
	if bounded.Len() != 3 {
		t.Fatalf("bounded.Len() after eviction = %d, want 3", bounded.Len())
	}
	if _, ok := bounded.Get("ep-short"); ok {
		t.Fatal("earliest-expiring entry ep-short was not evicted")
	}
	if _, ok := bounded.Get("ep-mid"); !ok {
		t.Fatal("ep-mid was unexpectedly evicted")
	}
	if _, ok := bounded.Get("ep-long"); !ok {
		t.Fatal("ep-long was unexpectedly evicted")
	}
	if _, ok := bounded.Get("ep-new"); !ok {
		t.Fatal("ep-new missing after Put")
	}

	// Verify expired entries are pruned before evicting any unexpired entry.
	clk.Advance(260 * time.Second) // ep-mid (250s) expired; ep-long (300s) and ep-new (400s) still valid.
	bounded.Put("ep-after-prune", TicketInfo{KeyID: 5, LifetimeSec: 500, PublicKey: pub1})
	if bounded.Len() != 3 {
		t.Fatalf("bounded.Len() after prune = %d, want 3", bounded.Len())
	}
	if _, ok := bounded.Get("ep-long"); !ok {
		t.Fatal("unexpired ep-long was evicted instead of expired ep-mid")
	}

	// Verify default capacity caps unbounded distinct endpoints.
	for i := 0; i < DefaultTicketCacheCapacity+20; i++ {
		cache.Put(fmt.Sprintf("ep-%d", i), TicketInfo{
			KeyID:       uint32(i + 1),
			LifetimeSec: 600,
			PublicKey:   pub1,
		})
	}
	if cache.Len() != DefaultTicketCacheCapacity {
		t.Fatalf("default cache.Len() = %d, want %d", cache.Len(), DefaultTicketCacheCapacity)
	}

	// Concurrent Put/Get/Invalidate/Delete stress test.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				ep := "concurrent-ep"
				cache.Put(ep, TicketInfo{KeyID: uint32(id*100 + i + 1), LifetimeSec: 600, PublicKey: pub1})
				_, _ = cache.Get(ep)
				cache.Invalidate(ep, uint32(id*100+i+1))
				if i%10 == 0 {
					cache.Delete(ep)
				}
			}
		}(g)
	}
	wg.Wait()
}

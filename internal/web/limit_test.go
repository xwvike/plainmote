package web

import (
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWindowLimiter(t *testing.T) {
	now := time.Now()
	limiter := newWindowLimiter(3, time.Minute)
	for i := 0; i < 3; i++ {
		if !limiter.allow("a", now) {
			t.Fatalf("attempt %d refused", i)
		}
	}
	if limiter.allow("a", now) || !limiter.blocked("a", now) {
		t.Fatal("the fourth attempt in a window is over the limit")
	}
	if limiter.blocked("b", now) || !limiter.allow("b", now) {
		t.Fatal("keys are counted apart")
	}
	if limiter.blocked("a", now.Add(time.Minute)) || !limiter.allow("a", now.Add(time.Minute)) {
		t.Fatal("a new window starts the count over")
	}

	// A flood of distinct keys stays bounded, and does not buy a blocked key
	// a fresh start.
	limiter = newWindowLimiter(2, time.Minute)
	limiter.maxKeys = 100
	limiter.allow("blocked", now)
	limiter.allow("blocked", now)
	for i := 0; i < 1000; i++ {
		limiter.allow(strconv.Itoa(i), now)
	}
	if len(limiter.hits) > 100 {
		t.Fatalf("the limiter holds %d keys", len(limiter.hits))
	}
	if !limiter.blocked("blocked", now) || limiter.allow("blocked", now) {
		t.Fatal("a flood of new keys freed a blocked one")
	}
	// With every slot blocked, a new key goes uncounted rather than freeing one.
	limiter = newWindowLimiter(1, time.Minute)
	limiter.maxKeys = 3
	for _, key := range []string{"a", "b", "c"} {
		limiter.allow(key, now)
	}
	if !limiter.allow("d", now) || len(limiter.hits) != 3 || !limiter.blocked("a", now) {
		t.Fatalf("a full limiter of blocked keys: %d keys", len(limiter.hits))
	}
	// Finished windows make room first.
	if !limiter.allow("d", now.Add(time.Minute)) || limiter.hits["d"] == nil {
		t.Fatal("a finished window was not made room of")
	}
}

func TestConversionStageLimiter(t *testing.T) {
	now := time.Now()
	limits := newRequestLimits(10 << 20)
	limits.stageGuard = newConversionStageLimiter(3, 2, 6, 12, 10*time.Minute, 256, 15*time.Second)

	// 1. Long monotonic history (10,005 versions!) uses O(1) map space (1 entry
	//    per (user, resource, action)) and never evicts or drops accounting.
	big := newConversionStageLimiter(3, 2, 6, 12, 10*time.Minute, 1<<30, 15*time.Second)
	for v := 10005; v >= 1; v-- {
		if ok, _ := big.allow("u-long", "r-long", "stage_seal", "b1", v, 50, now); !ok {
			t.Fatalf("long history v%d refused", v)
		}
	}
	if len(big.progress) != 1 {
		t.Fatalf("expected O(1) progress map entry for 10,005 versions, got %d", len(big.progress))
	}

	// 2. Normal forward progress in both directions (seal then immediate unseal
	//    in the same session); byte-window 429 does not consume repeat/restart slots.
	for _, action := range []string{"stage_seal", "stage_unseal"} {
		batch := "batch-" + action
		for v := 30; v >= 1; v-- {
			ok, retry := limits.allowConversionStage("u1", "r1", action, batch, v, 100, now)
			if !ok {
				if retry <= 0 {
					t.Fatalf("%s v%d refused without retry window", action, v)
				}
				now = now.Add(15 * time.Second)
				ok, _ = limits.allowConversionStage("u1", "r1", action, batch, v, 100, now)
				if !ok {
					t.Fatalf("%s v%d failed on retry after byte window reset", action, v)
				}
			}
		}
	}

	// 3. Cancel mid-batch (13 versions V14..V2) and restart with a new batch:
	//    succeeds cleanly (1 restart, 0 overwrites), while 4th batch is refused.
	now = now.Add(15 * time.Second)
	gRestart := newConversionStageLimiter(3, 2, 6, 12, 10*time.Minute, 1<<20, 15*time.Second)
	for v := 14; v >= 2; v-- {
		if ok, _ := gRestart.allow("u-cancel", "r-cancel", "stage_seal", "b1", v, 50, now); !ok {
			t.Fatalf("batch 1 v%d failed", v)
		}
	}
	for v := 14; v >= 1; v-- {
		if ok, _ := gRestart.allow("u-cancel", "r-cancel", "stage_seal", "b2", v, 50, now); !ok {
			t.Fatalf("batch 2 (after cancel) v%d failed", v)
		}
	}
	if ok, _ := gRestart.allow("u-cancel", "r-cancel", "stage_seal", "b3", 14, 50, now); !ok {
		t.Fatal("batch 3 should still be allowed")
	}
	if ok, retry := gRestart.allow("u-cancel", "r-cancel", "stage_seal", "b4", 14, 50, now); ok || retry <= 0 {
		t.Fatalf("4th batch in 10m should be refused, got ok=%v retry=%v", ok, retry)
	}

	// 4. Same-batch repeated overwrites of the same version stop after 3 attempts
	//    (1 initial + 2 repeats).
	now = now.Add(15 * time.Second)
	for attempt := 1; attempt <= 3; attempt++ {
		if ok, _ := limits.allowConversionStage("u2", "r2", "stage_seal", "b1", 1, 10, now); !ok {
			t.Fatalf("attempt %d refused prematurely", attempt)
		}
	}
	if ok, retry := limits.allowConversionStage("u2", "r2", "stage_seal", "b1", 1, 10, now); ok || retry <= 0 {
		t.Fatalf("4th repeat on same version must be refused, got ok=%v retry=%v", ok, retry)
	}

	// 5. Fail-closed capacity (P2-2): when maxKeys is saturated with active
	//    unexpired keys, new keys fail closed without evicting active keys or
	//    skipping accounting; expired entries free room cleanly.
	t.Run("fail closed capacity preserves active budgets", func(t *testing.T) {
		capLim := newConversionStageLimiter(3, 2, 6, 12, 10*time.Minute, 1000, 15*time.Second)
		capLim.maxKeys = 3
		for i := 1; i <= 3; i++ {
			u := "u" + strconv.Itoa(i)
			if ok, _ := capLim.allow(u, "r"+strconv.Itoa(i), "stage_seal", "b1", 10, 400, now); !ok {
				t.Fatalf("slot %d failed", i)
			}
		}
		// 4th distinct active user/resource must fail closed (never evict u1..u3).
		if ok, retry := capLim.allow("u4", "r4", "stage_seal", "b1", 10, 10, now); ok || retry <= 0 {
			t.Fatalf("overflow key must fail closed, got ok=%v retry=%v", ok, retry)
		}
		if len(capLim.progress) != 3 || capLim.bytes["u1"] == nil || capLim.bytes["u1"].count != 400 {
			t.Fatalf("active budgets were mutated or evicted on overflow: progress=%d u1=%+v", len(capLim.progress), capLim.bytes["u1"])
		}
		// Existing active user u1 can still advance its monotonic batch within byte budget!
		if ok, _ := capLim.allow("u1", "r1", "stage_seal", "b1", 9, 400, now); !ok {
			t.Fatal("existing active batch should continue advancing even at maxKeys")
		}
		if capLim.bytes["u1"].count != 800 {
			t.Fatalf("expected u1 bytes=800, got %d", capLim.bytes["u1"].count)
		}
		// After repeatWindow expires, expired keys are swept and u4 is admitted.
		later := now.Add(10 * time.Minute)
		if ok, _ := capLim.allow("u4", "r4", "stage_seal", "b1", 10, 10, later); !ok {
			t.Fatal("expired slots should make room for u4")
		}
	})

	// 6. Atomic concurrency check (P2-2): racing on the final repeat slot or
	//    final restart slot allows strictly 1 caller and charges bytes once.
	t.Run("atomic last repeat slot", func(t *testing.T) {
		g := newConversionStageLimiter(3, 1, 6, 12, 10*time.Minute, 1000, 15*time.Second)
		if ok, _ := g.allow("u", "r", "stage_seal", "b1", 1, 100, now); !ok {
			t.Fatal("1st attempt failed")
		}
		var allowed atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if ok, _ := g.allow("u", "r", "stage_seal", "b1", 1, 100, now); ok {
					allowed.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if allowed.Load() != 1 {
			t.Fatalf("expected exactly 1 allowed on last repeat slot, got %d", allowed.Load())
		}
		if got := g.bytes["u"].count; got != 200 {
			t.Fatalf("expected 200 bytes charged (no partial deduct), got %d", got)
		}
	})
	t.Run("atomic last restart slot", func(t *testing.T) {
		g := newConversionStageLimiter(5, 2, 1, 12, 10*time.Minute, 1000, 15*time.Second)
		if ok, _ := g.allow("u", "r1", "stage_seal", "b1", 5, 10, now); !ok {
			t.Fatal("r1 b1 failed")
		}
		if ok, _ := g.allow("u", "r2", "stage_seal", "b1", 5, 10, now); !ok {
			t.Fatal("r2 b1 failed")
		}
		var allowed atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, res := range []string{"r1", "r2"} {
			wg.Add(1)
			go func(r string) {
				defer wg.Done()
				<-start
				if ok, _ := g.allow("u", r, "stage_seal", "b2", 5, 100, now); ok {
					allowed.Add(1)
				}
			}(res)
		}
		close(start)
		wg.Wait()
		if allowed.Load() != 1 {
			t.Fatalf("expected exactly 1 allowed on last restart slot, got %d", allowed.Load())
		}
		if got := g.bytes["u"].count; got != 120 {
			t.Fatalf("expected 120 bytes charged, got %d", got)
		}
	})

	// 7. Concurrency cap allows 2 in-flight per user and isolates other users.
	if !limits.stageConc.acquire("u1") || !limits.stageConc.acquire("u1") {
		t.Fatal("first two concurrent slots should succeed")
	}
	if limits.stageConc.acquire("u1") {
		t.Fatal("3rd concurrent slot for same user should be refused")
	}
	if !limits.stageConc.acquire("u2") {
		t.Fatal("different user should not be blocked")
	}
	limits.stageConc.release("u1")
	if !limits.stageConc.acquire("u1") {
		t.Fatal("released slot should be reusable")
	}
	limits.stageConc.release("u1")
	limits.stageConc.release("u1")
	limits.stageConc.release("u2")
}

func TestConversionAccountCapacity(t *testing.T) {
	g := newRequestLimits(10 << 20).stageGuard
	g.maxKeys, g.maxPerUser = 3, 2
	now := time.Now()
	stage := func(user, resource string, version int, want bool) {
		t.Helper()
		ok, retry := g.allow(user, resource, "stage_seal", "batch", version, 10, now)
		if ok != want || (!ok && retry <= 0) {
			t.Fatalf("%s/%s v%d: allowed=%v retry=%s", user, resource, version, ok, retry)
		}
	}
	stage("a", "first", 2, true)
	now = now.Add(time.Second)
	stage("a", "second", 2, true)
	stage("a", "third", 2, false)
	stage("b", "other", 2, true)
	stage("a", "second", 1, true)
	if ok, retry := g.allow("a", "third", "stage_seal", "batch", 2, 10, now); ok || retry != g.repeatWindow-time.Second {
		t.Fatalf("account should wait for its first slot to expire: allowed=%v retry=%s", ok, retry)
	}
	if g.bytes["a"].count != 30 || g.perUser["a"] != 2 || g.perUser["b"] != 1 {
		t.Fatal("rejection charged bytes or an existing batch consumed another slot")
	}
	// Expire only the first slot. Its replacement must not evict either owner.
	now = now.Add(g.repeatWindow - time.Second)
	stage("a", "third", 2, true)
	stage("a", "fourth", 2, false)
	stage("b", "other", 1, true)
	now = now.Add(g.repeatWindow)
	stage("c", "new", 2, true)
	if len(g.perUser) != 1 || g.perUser["c"] != 1 || len(g.progress) != 1 {
		t.Fatal("expired progress left stale account counts")
	}
}

func TestAddressKey(t *testing.T) {
	for ip, want := range map[string]string{
		"203.0.113.7":               "203.0.113.7",
		"::ffff:203.0.113.7":        "::ffff:203.0.113.7",
		"2001:db8:1:2:aaaa::1":      "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff:ffff::9": "2001:db8:1:2::/64",
		"2001:db8:1:3::1":           "2001:db8:1:3::/64",
		"fe80::1%eth0":              "fe80::/64",
		"not an address":            "not an address",
	} {
		if got := addressKey(ip); got != want {
			t.Errorf("addressKey(%q) = %q, want %q", ip, got, want)
		}
	}
}

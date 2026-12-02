package cache

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xykcb-server/internal/model"
)

func TestTTLCacheHitExpiryAndEviction(t *testing.T) {
	now := time.Unix(1700000000, 0)
	c := New[string](2)
	c.now = func() time.Time { return now }

	if _, ok := c.Get("missing"); ok {
		t.Fatal("expected miss on empty cache")
	}

	c.Set("k1", "v1", 10*time.Second)
	c.Set("k2", "v2", 20*time.Second)
	if v, ok := c.Get("k1"); !ok || v != "v1" {
		t.Fatalf("expected k1=v1 hit, got %q %v", v, ok)
	}

	// Inserting k3 when full evicts oldest expiry (k1)
	c.Set("k3", "v3", 30*time.Second)
	if _, ok := c.Get("k1"); ok {
		t.Fatal("expected oldest entry k1 to be evicted when exceeding maxEntries=2")
	}
	if v, ok := c.Get("k2"); !ok || v != "v2" {
		t.Fatalf("expected k2=v2 retained, got %q %v", v, ok)
	}
	if v, ok := c.Get("k3"); !ok || v != "v3" {
		t.Fatalf("expected k3=v3 retained, got %q %v", v, ok)
	}

	// Advance past k2 expiry
	now = now.Add(21 * time.Second)
	if _, ok := c.Get("k2"); ok {
		t.Fatal("expected k2 to expire after TTL")
	}
	if v, ok := c.Get("k3"); !ok || v != "v3" {
		t.Fatalf("expected k3 still valid, got %q %v", v, ok)
	}
}

func TestTTLCacheGetOrFetchSingleFlightErrorAndCancel(t *testing.T) {
	c := New[int](16)
	var calls atomic.Int64

	const workers = 6
	results := make([]int, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		idx := i
		go func() {
			defer wg.Done()
			results[idx], errs[idx] = c.GetOrFetch(context.Background(), "shared", time.Minute, func(ctx context.Context) (int, error) {
				calls.Add(1)
				time.Sleep(30 * time.Millisecond)
				return 42, nil
			})
		}()
	}
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 underlying fetch across %d concurrent callers, got %d", workers, calls.Load())
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil || results[i] != 42 {
			t.Fatalf("worker %d unexpected result=%d err=%v", i, results[i], errs[i])
		}
	}

	// Subsequent call hits cache without invoking fn
	v, err := c.GetOrFetch(context.Background(), "shared", time.Minute, func(ctx context.Context) (int, error) {
		calls.Add(1)
		return 99, nil
	})
	if err != nil || v != 42 || calls.Load() != 1 {
		t.Fatalf("expected cached value 42 without extra fetch, got v=%d err=%v calls=%d", v, err, calls.Load())
	}

	// Errors must NOT be cached
	boom := errors.New("upstream failed")
	_, err = c.GetOrFetch(context.Background(), "errkey", time.Minute, func(ctx context.Context) (int, error) {
		calls.Add(1)
		return 0, boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected boom error, got %v", err)
	}
	v, err = c.GetOrFetch(context.Background(), "errkey", time.Minute, func(ctx context.Context) (int, error) {
		calls.Add(1)
		return 77, nil
	})
	if err != nil || v != 77 || calls.Load() != 3 {
		t.Fatalf("expected failed fetch not cached and next fetch returning 77, got v=%d err=%v calls=%d", v, err, calls.Load())
	}

	// Canceled caller returns timeout cleanly without aborting background single-flight population
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.GetOrFetch(canceledCtx, "slowkey", time.Minute, func(ctx context.Context) (int, error) {
		time.Sleep(25 * time.Millisecond)
		return 100, nil
	})
	if err == nil {
		t.Fatal("expected canceled caller to receive error")
	}
	time.Sleep(40 * time.Millisecond)
	if cachedVal, ok := c.Get("slowkey"); !ok || cachedVal != 100 {
		t.Fatalf("expected background fetch to complete and cache 100, got val=%d ok=%v", cachedVal, ok)
	}
}

func TestTTLCacheDeleteForceRefreshAndMidnightClamping(t *testing.T) {
	c := New[string](16)
	c.Set("p:a", "valA", time.Hour)
	c.Set("p:b", "valB", time.Hour)
	c.Set("other", "valO", time.Hour)

	c.Delete("other")
	if _, ok := c.Get("other"); ok {
		t.Fatal("expected Delete to remove other")
	}
	c.DeletePrefix("p:")
	if _, ok := c.Get("p:a"); ok {
		t.Fatal("expected DeletePrefix to remove p:a")
	}
	if _, ok := c.Get("p:b"); ok {
		t.Fatal("expected DeletePrefix to remove p:b")
	}

	// Force refresh bypasses cached value and updates stored cache
	c.Set("meta", "old", time.Hour)
	if v, ok := c.GetWithContext(context.Background(), "meta"); !ok || v != "old" {
		t.Fatalf("expected normal GetWithContext hit, got %q %v", v, ok)
	}
	forceCtx := WithForceRefresh(context.Background())
	if _, ok := c.GetWithContext(forceCtx, "meta"); ok {
		t.Fatal("expected GetWithContext with forceCtx to report miss")
	}
	var calls atomic.Int64
	fresh, err := c.GetOrFetch(forceCtx, "meta", time.Hour, func(ctx context.Context) (string, error) {
		calls.Add(1)
		return "new", nil
	})
	if err != nil || fresh != "new" || calls.Load() != 1 {
		t.Fatalf("expected force GetOrFetch to return new value, got %q err=%v calls=%d", fresh, err, calls.Load())
	}
	if v, ok := c.Get("meta"); !ok || v != "new" {
		t.Fatalf("expected cache updated with fresh value 'new', got %q %v", v, ok)
	}

	// Midnight clamping in Asia/Shanghai
	justBeforeMidnight := time.Date(2026, 12, 1, 23, 55, 0, 0, shanghaiLoc)
	if d := UntilNextShanghaiMidnight(justBeforeMidnight, 15*time.Minute); d != 5*time.Minute {
		t.Fatalf("expected clamped 5m before midnight, got %v", d)
	}
	midday := time.Date(2026, 12, 1, 12, 0, 0, 0, shanghaiLoc)
	if d := UntilNextShanghaiMidnight(midday, 15*time.Minute); d != 15*time.Minute {
		t.Fatalf("expected maxTTL 15m at midday, got %v", d)
	}
	almostMidnight := time.Date(2026, 12, 1, 23, 59, 59, 900_000_000, shanghaiLoc)
	if d := UntilNextShanghaiMidnight(almostMidnight, 15*time.Minute); d != time.Second {
		t.Fatalf("expected minimum floor 1s near midnight, got %v", d)
	}
}

func TestTTLCacheNoCrossUser401Contagion(t *testing.T) {
	c := New[string](16)
	leaderStarted := make(chan struct{})
	releaseLeader := make(chan struct{})
	var leaderErr error
	var leaderVal string
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		leaderVal, leaderErr = c.GetOrFetch(context.Background(), "shared-meta", time.Minute, func(ctx context.Context) (string, error) {
			close(leaderStarted)
			<-releaseLeader
			return "", model.NewAPIError(http.StatusUnauthorized, "SESSION_EXPIRED", "caller A expired", nil)
		})
	}()

	<-leaderStarted
	followerDone := make(chan struct{})
	var followerVal string
	var followerErr error
	var followerCalls atomic.Int64
	go func() {
		defer close(followerDone)
		followerVal, followerErr = c.GetOrFetch(context.Background(), "shared-meta", time.Minute, func(ctx context.Context) (string, error) {
			followerCalls.Add(1)
			return "fresh-value", nil
		})
	}()

	// Give follower goroutine a moment to join inFlight before releasing leader.
	time.Sleep(15 * time.Millisecond)
	close(releaseLeader)
	wg.Wait()
	<-followerDone

	if leaderErr == nil || leaderVal != "" {
		t.Fatalf("expected leader to fail with 401, got val=%q err=%v", leaderVal, leaderErr)
	}
	if followerErr != nil || followerVal != "fresh-value" || followerCalls.Load() != 1 {
		t.Fatalf("expected follower to fall back to its own credentials and succeed cleanly, got val=%q err=%v calls=%d", followerVal, followerErr, followerCalls.Load())
	}
	if cachedVal, ok := c.Get("shared-meta"); !ok || cachedVal != "fresh-value" {
		t.Fatalf("expected cache populated by follower's valid result, got val=%q ok=%v", cachedVal, ok)
	}
}

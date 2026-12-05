package cache

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"xykcb-server/internal/model"
)

const (
	defaultMaxEntries = 256
	defaultFetchWait  = 45 * time.Second
)

var shanghaiLoc = time.FixedZone("Asia/Shanghai", 8*3600)

type forceRefreshCtxKey struct{}

// WithForceRefresh marks ctx so TTLCache reads bypass cached entries and update them cleanly.
func WithForceRefresh(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, forceRefreshCtxKey{}, true)
}

// IsForceRefresh reports whether ctx requires bypassing cached metadata reads.
func IsForceRefresh(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(forceRefreshCtxKey{}).(bool)
	return v
}

// UntilNextShanghaiMidnight returns the duration until the next 00:00:00 in Asia/Shanghai, clamped to [1s, maxTTL].
func UntilNextShanghaiMidnight(now time.Time, maxTTL time.Duration) time.Duration {
	if maxTTL <= 0 {
		return 0
	}
	locNow := now.In(shanghaiLoc)
	nextMidnight := time.Date(locNow.Year(), locNow.Month(), locNow.Day()+1, 0, 0, 0, 0, shanghaiLoc)
	rem := nextMidnight.Sub(now)
	if rem < time.Second {
		rem = time.Second
	}
	if rem > maxTTL {
		return maxTTL
	}
	return rem
}

type entry[T any] struct {
	value     T
	expiresAt time.Time
}

type inFlightCall[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// TTLCache provides bounded in-memory TTL caching with per-key single-flight deduplication.
type TTLCache[T any] struct {
	mu         sync.RWMutex
	maxEntries int
	now        func() time.Time
	items      map[string]entry[T]
	inFlight   map[string]*inFlightCall[T]
}

// New constructs a bounded TTLCache with default capacity (256) when maxEntries <= 0.
func New[T any](maxEntries int) *TTLCache[T] {
	if maxEntries <= 0 {
		maxEntries = defaultMaxEntries
	}
	return &TTLCache[T]{
		maxEntries: maxEntries,
		now:        time.Now,
		items:      make(map[string]entry[T]),
		inFlight:   make(map[string]*inFlightCall[T]),
	}
}

// Get retrieves an unexpired cached entry by key.
func (c *TTLCache[T]) Get(key string) (T, bool) {
	now := c.now()
	c.mu.RLock()
	ent, ok := c.items[key]
	c.mu.RUnlock()
	if !ok || !ent.expiresAt.After(now) {
		var zero T
		return zero, false
	}
	return ent.value, true
}

// GetWithContext retrieves an unexpired cached entry unless ctx requests a force refresh.
func (c *TTLCache[T]) GetWithContext(ctx context.Context, key string) (T, bool) {
	if IsForceRefresh(ctx) {
		var zero T
		return zero, false
	}
	return c.Get(key)
}

// Delete removes a single cached entry by key.
func (c *TTLCache[T]) Delete(key string) {
	c.mu.Lock()
	delete(c.items, key)
	c.mu.Unlock()
}

// DeletePrefix removes all cached entries whose key starts with prefix.
func (c *TTLCache[T]) DeletePrefix(prefix string) {
	c.mu.Lock()
	for k := range c.items {
		if strings.HasPrefix(k, prefix) {
			delete(c.items, k)
		}
	}
	c.mu.Unlock()
}

// Set stores a cached entry with TTL, evicting expired or oldest entries if capacity is reached.
func (c *TTLCache[T]) Set(key string, val T, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setLocked(key, val, now, ttl)
}

func (c *TTLCache[T]) setLocked(key string, val T, now time.Time, ttl time.Duration) {
	if c.items == nil {
		c.items = make(map[string]entry[T])
	}
	if _, exists := c.items[key]; !exists && len(c.items) >= c.maxEntries {
		for k, ent := range c.items {
			if !ent.expiresAt.After(now) {
				delete(c.items, k)
			}
		}
		for len(c.items) >= c.maxEntries {
			var oldestKey string
			var oldestExp time.Time
			first := true
			for k, ent := range c.items {
				if first || ent.expiresAt.Before(oldestExp) {
					oldestKey = k
					oldestExp = ent.expiresAt
					first = false
				}
			}
			if oldestKey == "" {
				break
			}
			delete(c.items, oldestKey)
		}
	}
	c.items[key] = entry[T]{
		value:     val,
		expiresAt: now.Add(ttl),
	}
}

// GetOrFetch returns a valid cached value or runs fn once across concurrent callers sharing key.
// Non-nil errors are never cached. When ctx has WithForceRefresh, cached entries are bypassed and refreshed.
func (c *TTLCache[T]) GetOrFetch(ctx context.Context, key string, ttl time.Duration, fn func(context.Context) (T, error)) (T, error) {
	force := IsForceRefresh(ctx)
	if !force {
		if val, ok := c.Get(key); ok {
			return val, nil
		}
	}

	flightKey := key
	if force {
		flightKey = "force:" + key
	}

	c.mu.Lock()
	now := c.now()
	if !force {
		if ent, ok := c.items[key]; ok && ent.expiresAt.After(now) {
			c.mu.Unlock()
			return ent.value, nil
		}
	}
	if c.inFlight == nil {
		c.inFlight = make(map[string]*inFlightCall[T])
	}
	call, existing := c.inFlight[flightKey]
	if !existing {
		call = &inFlightCall[T]{done: make(chan struct{})}
		c.inFlight[flightKey] = call
	}
	c.mu.Unlock()

	if !existing {
		go func() {
			defer func() {
				if rec := recover(); rec != nil {
					slog.Error("panic recovered in cache fetch", "panic", rec, "key", key)
					var zero T
					call.val = zero
					call.err = model.NewAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "Internal error during cached fetch", nil)
				}
				c.mu.Lock()
				if c.inFlight[flightKey] == call {
					delete(c.inFlight, flightKey)
				}
				if call.err == nil && ttl > 0 {
					c.setLocked(key, call.val, c.now(), ttl)
				}
				c.mu.Unlock()
				close(call.done)
			}()

			fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultFetchWait)
			if force {
				fetchCtx = WithForceRefresh(fetchCtx)
			}
			defer cancel()
			call.val, call.err = fn(fetchCtx)
		}()
	}

	select {
	case <-call.done:
		if existing && call.err != nil {
			var apiErr *model.APIError
			if errors.As(call.err, &apiErr) && apiErr.HTTPStatus == http.StatusUnauthorized {
				fetchCtx, cancel := context.WithTimeout(ctx, defaultFetchWait)
				if force {
					fetchCtx = WithForceRefresh(fetchCtx)
				}
				defer cancel()
				val, err := fn(fetchCtx)
				if err == nil && ttl > 0 {
					c.Set(key, val, ttl)
				}
				return val, err
			}
		}
		return call.val, call.err
	case <-ctx.Done():
		var zero T
		return zero, model.NewAPIError(http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "Request canceled while fetching cached metadata", ctx.Err())
	}
}

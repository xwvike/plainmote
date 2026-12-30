package web

import (
	"sync"
	"sync/atomic"
	"time"

	"plainmote/internal/store"
)

type requestLimits struct {
	shareWrites  *windowLimiter
	authFailures *windowLimiter // bad tokens, per address

	// MCP clients registering themselves, and metadata documents fetched,
	// per address.
	registrations   *windowLimiter
	clientDocuments *windowLimiter
	// MCP calls, per authorization and per address, and the share links and
	// trash moves an authorization makes.
	mcpCalls     *windowLimiter
	mcpAddresses *windowLimiter
	mcpShares    *windowLimiter
	mcpDeletes   *windowLimiter
	// Quick shares made without an account, and the bytes they hold, per
	// address. Every one of them comes out of a single pool the whole
	// deployment shares, which one address must not be able to drain.
	pastes     *windowLimiter
	pasteBytes *windowLimiter
	// E2EE conversion staging guards: bound concurrency, repeated overwrites
	// of the same version+direction, and short-term staging bandwidth without
	// capping legitimate long-history forward progress or seal->unseal flows.
	stageConc  *concurrencyLimiter
	stageGuard *conversionStageLimiter
}

func newRequestLimits(maxContent int64) *requestLimits {
	stageByteBudget := 32 << 20
	if minSingle := int(maxContent + 64<<10); minSingle > stageByteBudget {
		stageByteBudget = minSingle
	}
	return &requestLimits{
		shareWrites:     newWindowLimiter(60, time.Minute),
		authFailures:    newWindowLimiter(30, time.Minute),
		registrations:   newWindowLimiter(20, time.Hour),
		clientDocuments: newWindowLimiter(30, 10*time.Minute),
		mcpCalls:        newWindowLimiter(300, time.Minute),
		mcpAddresses:    newWindowLimiter(600, time.Minute),
		mcpShares:       newWindowLimiter(30, time.Hour),
		mcpDeletes:      newWindowLimiter(30, time.Hour),
		pastes:          newWindowLimiter(120, time.Hour),
		pasteBytes:      newWindowLimiter(256<<20, 24*time.Hour),
		stageConc:       newConcurrencyLimiter(2),
		stageGuard:      newConversionStageLimiter(3, 2, 6, 12, 10*time.Minute, stageByteBudget, 15*time.Second),
	}
}

// allowConversionStage atomically validates and charges batch restarts,
// same-batch repeated/out-of-order staging and short-term staging bytes.
// Refused calls mutate no counters.
func (r *requestLimits) allowConversionStage(userID, resourceID, action, batch string, version, size int, now time.Time) (bool, time.Duration) {
	return r.stageGuard.allow(userID, resourceID, action, batch, version, size, now)
}

type conversionKey struct {
	user, resource, action string
}

type conversionProgress struct {
	since   time.Time
	batch   string
	low     int
	high    int
	batches int
	repeats int
}

// conversionStageLimiter bounds conversion staging in O(1) memory per active
// (user, resource, action) tuple rather than per version number, so arbitrarily
// long monotonic histories never fill the map or lose accounting. All checks
// and deductions run under one mutex; when any map reaches maxKeys with no
// expired entries to reclaim, new keys fail closed instead of evicting active
// budgets or skipping accounting.
type conversionStageLimiter struct {
	// Count denials only. Retain no extra per-user state for reporting.
	concurrencyDenied, repeatDenied, bytesDenied, slotsDenied atomic.Int64

	mu           sync.Mutex
	maxKeys      int
	maxPerUser   int
	batchLimit   int // max distinct batches per (user, resource, action) per repeatWindow
	repeatLimit  int // max non-monotonic/repeated stages per (user, resource, action) per repeatWindow
	restartLimit int // max batch restarts (2nd+ batch) per user per repeatWindow
	overwriteLim int // max same-batch repeats per user per repeatWindow
	repeatWindow time.Duration
	byteLimit    int
	byteWindow   time.Duration

	progress   map[conversionKey]*conversionProgress
	perUser    map[string]int
	restarts   map[string]*windowCount
	overwrites map[string]*windowCount
	bytes      map[string]*windowCount
	swept      time.Time
}

func newConversionStageLimiter(batchLimit, repeatLimit, restartLimit, overwriteLimit int, repeatWindow time.Duration, byteLimit int, byteWindow time.Duration) *conversionStageLimiter {
	return &conversionStageLimiter{
		maxKeys:      10000,
		maxPerUser:   1000, // At most 10% of progress slots, independent of history length.
		batchLimit:   batchLimit,
		repeatLimit:  repeatLimit,
		restartLimit: restartLimit,
		overwriteLim: overwriteLimit,
		repeatWindow: repeatWindow,
		byteLimit:    byteLimit,
		byteWindow:   byteWindow,
		progress:     map[conversionKey]*conversionProgress{},
		perUser:      map[string]int{},
		restarts:     map[string]*windowCount{},
		overwrites:   map[string]*windowCount{},
		bytes:        map[string]*windowCount{},
	}
}

// Check the short byte window before database reads without reserving a slot.
// Concurrent uploads must still pass the same check at admission.
func (c *conversionStageLimiter) byteRetry(userID string, size int, now time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	retry := c.byteRetryLocked(userID, size, now)
	if retry > 0 {
		c.bytesDenied.Add(1)
	}
	return retry
}

func (c *conversionStageLimiter) byteRetryLocked(userID string, size int, now time.Time) time.Duration {
	b := activeCount(c.bytes, userID, c.byteWindow, now)
	if b != nil && b.count+size > c.byteLimit {
		return max(b.since.Add(c.byteWindow).Sub(now), time.Second)
	}
	if size > c.byteLimit {
		return c.byteWindow
	}
	return 0
}

func (c *conversionStageLimiter) allow(userID, resourceID, action, batch string, version, size int, now time.Time) (bool, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Sub(c.swept) >= c.byteWindow {
		c.sweepExpiredLocked(now)
	}

	pKey := conversionKey{userID, resourceID, action}
	p := c.progress[pKey]
	if p != nil && now.Sub(p.since) >= c.repeatWindow {
		c.dropProgressLocked(pKey)
		p = nil
	}

	var isRestart, isRepeat bool
	if p != nil {
		if p.batch != batch {
			isRestart = true
		} else if version >= p.low && version <= p.high {
			isRepeat = true
		}
	}

	// 1. Validate all budgets before mutating any state.
	if isRestart {
		if p.batches >= c.batchLimit {
			c.repeatDenied.Add(1)
			return false, max(p.since.Add(c.repeatWindow).Sub(now), time.Second)
		}
		if r := activeCount(c.restarts, userID, c.repeatWindow, now); r != nil && r.count >= c.restartLimit {
			c.repeatDenied.Add(1)
			return false, max(r.since.Add(c.repeatWindow).Sub(now), time.Second)
		}
	}
	if isRepeat {
		if p.repeats >= c.repeatLimit {
			c.repeatDenied.Add(1)
			return false, max(p.since.Add(c.repeatWindow).Sub(now), time.Second)
		}
		if o := activeCount(c.overwrites, userID, c.repeatWindow, now); o != nil && o.count >= c.overwriteLim {
			c.repeatDenied.Add(1)
			return false, max(o.since.Add(c.repeatWindow).Sub(now), time.Second)
		}
	}
	if retry := c.byteRetryLocked(userID, size, now); retry > 0 {
		c.bytesDenied.Add(1)
		return false, retry
	}
	b := c.bytes[userID]

	// 2. Enforce fail-closed map capacity before mutating any map: sweep
	//    expired entries once, never evict active in-window entries.
	needsCapacity := func(sizeNow int, exists bool) bool {
		return !exists && sizeNow >= c.maxKeys
	}
	full := func() bool {
		return (p == nil && c.perUser[userID] >= c.maxPerUser) ||
			needsCapacity(len(c.progress), p != nil) ||
			needsCapacity(len(c.bytes), b != nil) ||
			(isRestart && needsCapacity(len(c.restarts), c.restarts[userID] != nil)) ||
			(isRepeat && needsCapacity(len(c.overwrites), c.overwrites[userID] != nil))
	}
	if full() {
		c.sweepExpiredLocked(now)
		if p == nil && (c.perUser[userID] >= c.maxPerUser || len(c.progress) >= c.maxKeys) {
			// A slot only opens when a record expires. At the account limit,
			// another user's earlier expiry cannot help this request.
			wait := c.repeatWindow
			for key, entry := range c.progress {
				if key.user == userID || c.perUser[userID] < c.maxPerUser {
					wait = min(wait, entry.since.Add(c.repeatWindow).Sub(now))
				}
			}
			c.slotsDenied.Add(1)
			return false, max(wait, time.Second)
		}
		if full() {
			c.slotsDenied.Add(1)
			return false, 5 * time.Second
		}
	}

	// 3. Commit all deductions atomically.
	if b == nil {
		b = &windowCount{since: now}
		c.bytes[userID] = b
	}
	b.count += size

	switch {
	case p == nil:
		c.perUser[userID]++
		c.progress[pKey] = &conversionProgress{
			since: now, batch: batch, low: version, high: version, batches: 1,
		}
	case isRestart:
		p.batch = batch
		p.low, p.high = version, version
		p.batches++
		incCount(c.restarts, userID, c.repeatWindow, now)
	case isRepeat:
		p.repeats++
		incCount(c.overwrites, userID, c.repeatWindow, now)
	default:
		if version < p.low {
			p.low = version
		}
		if version > p.high {
			p.high = version
		}
	}
	return true, 0
}

func (c *conversionStageLimiter) dropProgressLocked(key conversionKey) {
	delete(c.progress, key)
	c.perUser[key.user]--
	if c.perUser[key.user] == 0 {
		delete(c.perUser, key.user)
	}
}

func (c *conversionStageLimiter) sweepExpiredLocked(now time.Time) {
	c.swept = now
	for k, e := range c.progress {
		if now.Sub(e.since) >= c.repeatWindow {
			c.dropProgressLocked(k)
		}
	}
	for k, e := range c.restarts {
		if now.Sub(e.since) >= c.repeatWindow {
			delete(c.restarts, k)
		}
	}
	for k, e := range c.overwrites {
		if now.Sub(e.since) >= c.repeatWindow {
			delete(c.overwrites, k)
		}
	}
	for k, e := range c.bytes {
		if now.Sub(e.since) >= c.byteWindow {
			delete(c.bytes, k)
		}
	}
}

func activeCount(m map[string]*windowCount, key string, window time.Duration, now time.Time) *windowCount {
	e := m[key]
	if e == nil {
		return nil
	}
	if now.Sub(e.since) >= window {
		delete(m, key)
		return nil
	}
	return e
}

func incCount(m map[string]*windowCount, key string, window time.Duration, now time.Time) {
	e := activeCount(m, key, window, now)
	if e == nil {
		e = &windowCount{since: now}
		m[key] = e
	}
	e.count++
}

type concurrencyLimiter struct {
	limit  int
	mu     sync.Mutex
	active map[string]int
}

func newConcurrencyLimiter(limit int) *concurrencyLimiter {
	return &concurrencyLimiter{limit: limit, active: map[string]int{}}
}

func (c *concurrencyLimiter) acquire(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active[key] >= c.limit {
		return false
	}
	c.active[key]++
	return true
}

func (c *concurrencyLimiter) release(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := c.active[key]; n <= 1 {
		delete(c.active, key)
	} else {
		c.active[key] = n - 1
	}
}

// addressKey is what a limit counts a client address as: see store.AddressKey.
func addressKey(ip string) string { return store.AddressKey(ip) }

// windowLimiter counts attempts per key in fixed windows: at most limit in
// each window. It lives in memory, which is enough for one process; a restart
// forgets the counts, and every limit here is a brake on guessing and on
// floods, not an accounting.
type windowLimiter struct {
	limit  int
	window time.Duration
	// maxKeys bounds the memory a flood of distinct keys can take. Past it,
	// finished windows are dropped, then keys still within their limit; a key
	// over its limit is kept until its window ends, so a flood of new keys
	// cannot buy a blocked one a fresh start. With every slot held by a
	// blocked key, a new key goes uncounted: a brake that sometimes forgets
	// beats a process that runs out of memory.
	maxKeys int

	mu    sync.Mutex
	hits  map[string]*windowCount
	swept time.Time
}

type windowCount struct {
	count int
	since time.Time
}

func newWindowLimiter(limit int, window time.Duration) *windowLimiter {
	return &windowLimiter{limit: limit, window: window, maxKeys: 10000, hits: map[string]*windowCount{}}
}

// allow counts one attempt for key and reports whether it is within the limit.
func (l *windowLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.current(key, now)
	if entry == nil {
		return true
	}
	entry.count++
	return entry.count <= l.limit
}

// spend takes n from what key may use in its window and reports whether
// there was that much left. What is refused is not taken, so a refused large
// request leaves room for a smaller one.
func (l *windowLimiter) spend(key string, n int, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.current(key, now)
	if entry == nil {
		return true
	}
	if entry.count+n > l.limit {
		return false
	}
	entry.count += n
	return true
}

// retryIn is how long until key's window ends and its count starts afresh.
func (l *windowLimiter) retryIn(key string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.hits[key]
	if entry == nil {
		return 0
	}
	return max(entry.since.Add(l.window).Sub(now), 0)
}

// current is key's count in its current window, started afresh when the last
// one has ended. It is nil when there is no room to count a new key.
func (l *windowLimiter) current(key string, now time.Time) *windowCount {
	l.sweep(now)
	entry := l.hits[key]
	switch {
	case entry != nil && now.Sub(entry.since) >= l.window:
		entry.count, entry.since = 0, now
	case entry == nil:
		if len(l.hits) >= l.maxKeys && !l.makeRoom(now) {
			return nil
		}
		entry = &windowCount{since: now}
		l.hits[key] = entry
	}
	return entry
}

// makeRoom frees a slot for a new key: a finished window if there is one,
// otherwise a key still within its limit. It reports false when every key
// held is over its limit.
func (l *windowLimiter) makeRoom(now time.Time) bool {
	l.swept = time.Time{}
	l.sweep(now)
	if len(l.hits) < l.maxKeys {
		return true
	}
	for key, entry := range l.hits {
		if entry.count < l.limit {
			delete(l.hits, key)
			return true
		}
	}
	return false
}

// blocked reports whether key has used up its window, without counting.
func (l *windowLimiter) blocked(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.hits[key]
	return entry != nil && now.Sub(entry.since) < l.window && entry.count >= l.limit
}

// hitsUnlocked returns key's count in its active window; caller owns locking.
func (l *windowLimiter) hitsUnlocked(key string, now time.Time) int {
	entry := l.hits[key]
	if entry == nil || now.Sub(entry.since) >= l.window {
		return 0
	}
	return entry.count
}

// retryInUnlocked returns time until key's active window resets; caller owns locking.
func (l *windowLimiter) retryInUnlocked(key string, now time.Time) time.Duration {
	entry := l.hits[key]
	if entry == nil {
		return 0
	}
	return max(entry.since.Add(l.window).Sub(now), 0)
}

// sweep drops finished windows now and then, so keys nobody repeats do not
// pile up.
func (l *windowLimiter) sweep(now time.Time) {
	if now.Sub(l.swept) < l.window {
		return
	}
	l.swept = now
	for key, entry := range l.hits {
		if now.Sub(entry.since) >= l.window {
			delete(l.hits, key)
		}
	}
}

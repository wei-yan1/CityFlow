package authn

import (
	"context"
	"errors"
	"math/rand"
	"strings"
	"sync"
	"time"
)

// StatusChecker asks the account authority whether a subject is still active.
// Implementations should return (false, nil) for a known inactive account and
// a non-nil error only when the authority cannot answer.
type StatusChecker func(context.Context, string, string) (bool, error)

// StatusCache is a short-lived, per-process account-status cache. JWT
// verification remains local; misses are bounded, coalesced, and cooled down
// briefly after authority failures.
type StatusCache struct {
	check          StatusChecker
	ttl            time.Duration
	ttlJitter      time.Duration
	checkTimeout   time.Duration
	failureBackoff time.Duration
	now            func() time.Time

	mu       sync.Mutex
	entries  map[string]statusEntry
	failures map[string]time.Time
	flights  map[string]*statusCall
	checks   chan struct{}
}

type statusEntry struct {
	active  bool
	expires time.Time
}

type statusCall struct {
	done        chan struct{}
	active      bool
	err         error
	invalidated bool
}

type StatusCacheOptions struct {
	TTL            time.Duration
	TTLJitter      time.Duration
	CheckTimeout   time.Duration
	FailureBackoff time.Duration
}

func NewStatusCache(ttl time.Duration, check StatusChecker) *StatusCache {
	return NewStatusCacheWithOptions(StatusCacheOptions{TTL: ttl}, check)
}

func NewStatusCacheWithOptions(options StatusCacheOptions, check StatusChecker) *StatusCache {
	if options.TTL <= 0 {
		options.TTL = time.Minute
	}
	if options.TTLJitter < 0 {
		options.TTLJitter = 0
	} else if options.TTLJitter == 0 && options.TTL >= 10*time.Second {
		options.TTLJitter = options.TTL / 10
	}
	if options.TTLJitter > options.TTL/2 {
		options.TTLJitter = options.TTL / 2
	}
	if options.CheckTimeout <= 0 {
		options.CheckTimeout = 500 * time.Millisecond
	}
	if options.FailureBackoff <= 0 {
		options.FailureBackoff = 250 * time.Millisecond
	}
	return &StatusCache{
		check:          check,
		ttl:            options.TTL,
		ttlJitter:      options.TTLJitter,
		checkTimeout:   options.CheckTimeout,
		failureBackoff: options.FailureBackoff,
		now:            func() time.Time { return time.Now().UTC() },
		entries:        make(map[string]statusEntry),
		failures:       make(map[string]time.Time),
		flights:        make(map[string]*statusCall),
		checks:         make(chan struct{}, 64),
	}
}

// IsActive returns a cached status or performs one bounded authoritative check.
// Concurrent misses for the same subject share one in-flight check. An
// authority error fails closed and suppresses immediate retry bursts.
func (c *StatusCache) IsActive(ctx context.Context, subject, token string) (bool, error) {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return false, errors.New("account subject is required")
	}
	if active, ok := c.lookup(subject); ok {
		return active, nil
	}
	if c.check == nil {
		return false, errors.New("account status checker is unavailable")
	}

	c.mu.Lock()
	if entry, ok := c.entries[subject]; ok {
		if c.now().Before(entry.expires) {
			c.mu.Unlock()
			return entry.active, nil
		}
		delete(c.entries, subject)
	}
	if retryAt, ok := c.failures[subject]; ok {
		if c.now().Before(retryAt) {
			c.mu.Unlock()
			return false, errors.New("account status check is cooling down")
		}
		delete(c.failures, subject)
	}
	if call, ok := c.flights[subject]; ok {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-call.done:
			return call.active, call.err
		}
	}
	call := &statusCall{done: make(chan struct{})}
	c.flights[subject] = call
	c.mu.Unlock()

	var active bool
	var err error
	select {
	case c.checks <- struct{}{}:
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.checkTimeout)
		active, err = c.check(checkCtx, subject, token)
		cancel()
		<-c.checks
	default:
		err = errors.New("account status check capacity is full")
	}

	c.mu.Lock()
	call.active, call.err = active, err
	invalidated := call.invalidated
	if err == nil && !invalidated {
		delete(c.failures, subject)
		c.storeLocked(subject, active)
	} else if err != nil && !errors.Is(err, context.Canceled) && c.failureBackoff > 0 {
		if len(c.failures) >= 4096 {
			c.purgeFailuresLocked()
		}
		if len(c.failures) < 4096 {
			c.failures[subject] = c.now().Add(c.failureBackoff)
		}
	}
	if invalidated && err == nil {
		err = errors.New("account status changed during check; retry required")
		call.err = err
	}
	delete(c.flights, subject)
	close(call.done)
	c.mu.Unlock()
	return active, err
}

// Remember seeds a verified account status without an authority call.
func (c *StatusCache) Remember(subject string, active bool) {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return
	}
	c.store(subject, active)
}

// Invalidate removes cached status after an account-status event.
func (c *StatusCache) Invalidate(subject string) {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return
	}
	c.mu.Lock()
	delete(c.entries, subject)
	delete(c.failures, subject)
	if call, ok := c.flights[subject]; ok {
		call.invalidated = true
	}
	c.mu.Unlock()
}

func (c *StatusCache) lookup(subject string) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[subject]
	if !ok {
		return false, false
	}
	if !c.now().Before(entry.expires) {
		delete(c.entries, subject)
		return false, false
	}
	return entry.active, true
}

func (c *StatusCache) store(subject string, active bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storeLocked(subject, active)
}

func (c *StatusCache) storeLocked(subject string, active bool) {
	if len(c.entries) >= 4096 {
		c.purgeExpiredLocked()
	}
	if _, exists := c.entries[subject]; !exists && len(c.entries) >= 4096 {
		var oldestSubject string
		var oldestExpiry time.Time
		for candidate, entry := range c.entries {
			if oldestSubject == "" || entry.expires.Before(oldestExpiry) {
				oldestSubject, oldestExpiry = candidate, entry.expires
			}
		}
		delete(c.entries, oldestSubject)
	}
	jitter := time.Duration(0)
	if c.ttlJitter > 0 {
		jitter = time.Duration(rand.Int63n(int64(c.ttlJitter)*2+1)) - c.ttlJitter
	}
	ttl := c.ttl + jitter
	if ttl <= 0 {
		ttl = time.Millisecond
	}
	c.entries[subject] = statusEntry{active: active, expires: c.now().Add(ttl)}
}

func (c *StatusCache) purgeExpiredLocked() {
	now := c.now()
	for subject, entry := range c.entries {
		if !now.Before(entry.expires) {
			delete(c.entries, subject)
		}
	}
}

func (c *StatusCache) purgeFailuresLocked() {
	now := c.now()
	for subject, retryAt := range c.failures {
		if !now.Before(retryAt) {
			delete(c.failures, subject)
		}
	}
}

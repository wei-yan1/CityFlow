package inbox

import (
	"container/list"
	"sync"
	"time"
)

// unreadCacheTTL bounds cross-instance staleness of the unread badge. One
// second is enough to absorb a page that polls the badge on every render while
// staying invisible to a user who just marked something read.
const unreadCacheTTL = time.Second

// unreadCache is a bounded LRU with a per-entry TTL. The previous
// implementation used a plain sync.Map that never evicted: every distinct user
// that ever called the unread endpoint stayed in memory for the process
// lifetime. Capacity is small because entries are one integer each.
type unreadCache struct {
	mu    sync.Mutex
	max   int
	ttl   time.Duration
	items map[string]*list.Element
	order *list.List
	now   func() time.Time
}

type unreadEntry struct {
	userID    string
	count     int
	expiresAt time.Time
}

func newUnreadCache(max int, ttl time.Duration, now func() time.Time) *unreadCache {
	if max <= 0 {
		max = 4096
	}
	if ttl <= 0 {
		ttl = unreadCacheTTL
	}
	if now == nil {
		now = time.Now
	}
	return &unreadCache{max: max, ttl: ttl, items: make(map[string]*list.Element, max), order: list.New(), now: now}
}

func (c *unreadCache) Get(userID string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.items[userID]
	if !ok {
		return 0, false
	}
	entry := element.Value.(*unreadEntry)
	if !c.now().Before(entry.expiresAt) {
		c.order.Remove(element)
		delete(c.items, userID)
		return 0, false
	}
	c.order.MoveToFront(element)
	return entry.count, true
}

func (c *unreadCache) Set(userID string, count int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	expiresAt := c.now().Add(c.ttl)
	if element, ok := c.items[userID]; ok {
		entry := element.Value.(*unreadEntry)
		entry.count = count
		entry.expiresAt = expiresAt
		c.order.MoveToFront(element)
		return
	}
	c.items[userID] = c.order.PushFront(&unreadEntry{userID: userID, count: count, expiresAt: expiresAt})
	for c.order.Len() > c.max {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*unreadEntry).userID)
	}
}

func (c *unreadCache) Delete(userID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.items[userID]; ok {
		c.order.Remove(element)
		delete(c.items, userID)
	}
}

func (c *unreadCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

package mailbox

import (
	"sync"
	"time"
)

type orderKey struct {
	account, folder       string
	validity, next, count uint32
}

type uidOrder struct {
	ids     []uint32
	expires time.Time
}

// Reuse only immutable UID order. Read flags, subjects and bodies always come from the provider.
type dateOrderCache struct {
	mu     sync.Mutex
	orders map[orderKey]uidOrder
	size   int
}

const (
	orderLifetime   = 5 * time.Minute
	maxOrderEntries = 128
	maxRetainedUIDs = 1 << 20
)

func (c *dateOrderCache) lookup(key orderKey) ([]uint32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.orders[key]
	return entry.ids, ok && time.Now().Before(entry.expires)
}

func (c *dateOrderCache) remember(key orderKey, ids []uint32) {
	if key.validity == 0 || key.next == 0 || len(ids) == 0 || len(ids) > maxRetainedUIDs {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.orders == nil {
		c.orders = make(map[orderKey]uidOrder)
	}
	now := time.Now()
	for k, v := range c.orders {
		if !v.expires.After(now) || (k.account == key.account && k.folder == key.folder) {
			c.remove(k)
		}
	}
	for c.size+len(ids) > maxRetainedUIDs || len(c.orders) >= maxOrderEntries {
		var oldest orderKey
		var expiry time.Time
		for k, v := range c.orders {
			if expiry.IsZero() || v.expires.Before(expiry) {
				oldest, expiry = k, v.expires
			}
		}
		c.remove(oldest)
	}
	c.orders[key] = uidOrder{ids, now.Add(orderLifetime)}
	c.size += len(ids)
}

func (c *dateOrderCache) remove(key orderKey) {
	c.size -= len(c.orders[key].ids)
	delete(c.orders, key)
}

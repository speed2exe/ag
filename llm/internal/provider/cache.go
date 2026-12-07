package provider

import (
	"slices"
	"sync"
)

// MaxCachedThoughts bounds the number of tool-call thought entries retained in
// memory by ThoughtCache so long-running processes do not leak memory.
const MaxCachedThoughts = 4096

// ThoughtCache stores a bounded FIFO cache of provider-specific thought items
// keyed by tool call ID using a fixed-size ring buffer. Stored and returned
// slices are cloned so concurrent turns cannot alias or mutate cached items.
type ThoughtCache[T any] struct {
	mu      sync.Mutex
	entries map[string][]T
	ring    [MaxCachedThoughts]string
	next    int
}

// Put stores a clone of items under callID, evicting the oldest entry once
// MaxCachedThoughts is reached.
func (c *ThoughtCache[T]) Put(callID string, items []T) {
	if c == nil || callID == "" || len(items) == 0 {
		return
	}
	cloned := slices.Clone(items)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string][]T)
	}
	if _, exists := c.entries[callID]; !exists {
		if len(c.entries) == MaxCachedThoughts {
			delete(c.entries, c.ring[c.next])
		}
		c.ring[c.next] = callID
		c.next = (c.next + 1) % MaxCachedThoughts
	}
	c.entries[callID] = cloned
}

// Get returns a clone of the cached items for callID, or (nil, false) if
// absent or if c is nil.
func (c *ThoughtCache[T]) Get(callID string) ([]T, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	items, ok := c.entries[callID]
	if !ok {
		return nil, false
	}
	return slices.Clone(items), true
}

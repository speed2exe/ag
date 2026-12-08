package provider

import (
	"slices"
	"sync"
)

// maxCachedThoughts bounds the number of tool-call thought entries retained in
// memory by ThoughtCache so long-running processes do not leak memory.
const maxCachedThoughts = 4096

// ThoughtCache stores a bounded FIFO cache of provider-specific thought items
// keyed by tool call ID. Stored slices are cloned on Put and treated as
// immutable by callers.
type ThoughtCache[T any] struct {
	mu      sync.Mutex
	entries map[string][]T
	ring    []string
	next    int
}

// Put stores a clone of items under callID, evicting the oldest entry once
// maxCachedThoughts is reached.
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
		if len(c.ring) < maxCachedThoughts {
			c.ring = append(c.ring, callID)
		} else {
			delete(c.entries, c.ring[c.next])
			c.ring[c.next] = callID
			c.next = (c.next + 1) % maxCachedThoughts
		}
	}
	c.entries[callID] = cloned
}

// Get returns the cached items for callID, or nil if absent or if c is nil.
// Callers must not mutate the returned slice.
func (c *ThoughtCache[T]) Get(callID string) []T {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries[callID]
}

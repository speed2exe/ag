package a2aserver

import (
	"context"
	"sync"
)

type lockEntry struct {
	sem  chan struct{}
	refs int
}

// keyedLock provides per-key mutual exclusion (optionally context-aware) so
// operations on the same key are serialized without blocking unrelated keys.
// The zero value is ready for use.
type keyedLock struct {
	mu      sync.Mutex
	entries map[string]*lockEntry
}

func (k *keyedLock) acquireEntry(key string) *lockEntry {
	k.mu.Lock()
	if k.entries == nil {
		k.entries = make(map[string]*lockEntry)
	}
	entry := k.entries[key]
	if entry == nil {
		entry = &lockEntry{sem: make(chan struct{}, 1)}
		k.entries[key] = entry
	}
	entry.refs++
	k.mu.Unlock()
	return entry
}

func (k *keyedLock) lock(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entry := k.acquireEntry(key)

	select {
	case entry.sem <- struct{}{}:
		return sync.OnceFunc(func() {
			<-entry.sem
			k.release(key, entry)
		}), nil
	case <-ctx.Done():
		k.release(key, entry)
		return nil, ctx.Err()
	}
}

func (k *keyedLock) lockUninterruptible(key string) func() {
	entry := k.acquireEntry(key)
	entry.sem <- struct{}{}
	return sync.OnceFunc(func() {
		<-entry.sem
		k.release(key, entry)
	})
}

func (k *keyedLock) release(key string, entry *lockEntry) {
	k.mu.Lock()
	entry.refs--
	if entry.refs == 0 && k.entries[key] == entry {
		delete(k.entries, key)
	}
	k.mu.Unlock()
}

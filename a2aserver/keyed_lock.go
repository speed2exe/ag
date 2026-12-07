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
type keyedLock[K comparable] struct {
	mu      sync.Mutex
	entries map[K]*lockEntry
}

func (k *keyedLock[K]) acquireEntry(key K) *lockEntry {
	k.mu.Lock()
	if k.entries == nil {
		k.entries = make(map[K]*lockEntry)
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

func (k *keyedLock[K]) lock(ctx context.Context, key K) (func(), error) {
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

func (k *keyedLock[K]) lockUninterruptible(key K) func() {
	unlock, _ := k.lock(context.Background(), key)
	return unlock
}

func (k *keyedLock[K]) release(key K, entry *lockEntry) {
	k.mu.Lock()
	entry.refs--
	if entry.refs == 0 {
		delete(k.entries, key)
	}
	k.mu.Unlock()
}

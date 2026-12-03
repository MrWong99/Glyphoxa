package limits

import (
	"context"
	"sync"

	"github.com/google/uuid"
)

// keyLock is a map of per-key mutexes that waits ctx-aware and frees a key's
// entry when its last holder or waiter leaves, so the map holds only keys
// in use.
type keyLock struct {
	mu   sync.Mutex
	keys map[uuid.UUID]*keyEntry
}

type keyEntry struct {
	ch   chan struct{} // capacity 1: holding the token is holding the lock
	refs int
}

func newKeyLock() *keyLock { return &keyLock{keys: make(map[uuid.UUID]*keyEntry)} }

// lock acquires key's lock or returns ctx's error. The returned func unlocks.
func (k *keyLock) lock(ctx context.Context, key uuid.UUID) (func(), error) {
	k.mu.Lock()
	e := k.keys[key]
	if e == nil {
		e = &keyEntry{ch: make(chan struct{}, 1)}
		k.keys[key] = e
	}
	e.refs++
	k.mu.Unlock()

	select {
	case e.ch <- struct{}{}:
		return func() {
			<-e.ch
			k.release(key, e)
		}, nil
	case <-ctx.Done():
		k.release(key, e)
		return nil, ctx.Err()
	}
}

func (k *keyLock) release(key uuid.UUID, e *keyEntry) {
	k.mu.Lock()
	e.refs--
	if e.refs == 0 {
		delete(k.keys, key)
	}
	k.mu.Unlock()
}

// size is the number of keys in use (tests).
func (k *keyLock) size() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.keys)
}

// Copyright 2026 The Gitea Authors. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package session

import (
	"time"

	cmap "github.com/orcaman/concurrent-map/v2"

	"gitea.com/go-chi/session/core"
	"gitea.com/go-chi/session/index"
)

// memSessionIndex implements index.SessionIndex.
// It holds a snapshot of the SID list and a reference to the ConcurrentMap
// so that Release can persist changes.
//
// CAS semantics: oldSids records the value at ReadIndex time.
// Release uses Upsert / RemoveCb (which run under the shard lock) to
// atomically compare-and-swap. If a concurrent writer modified the node
// between ReadIndex and Release, ErrLockConflict is returned.
type memSessionIndex struct {
	idx     *cmap.ConcurrentMap[string, []string]
	key     index.IndexKey
	sids    []string // current snapshot (updated by Set)
	oldSids []string // snapshot at ReadIndex time, used as CAS baseline
	dirty   bool     // Set was called
	delete  bool     // Set was called with nil/empty → delete on Release
}

// Get returns the list of session IDs for this index node.
func (h *memSessionIndex) Get() []string {
	return h.sids
}

// Set replaces the in-memory SID list. It does not persist.
// nil or empty marks the node for deletion on Release.
func (h *memSessionIndex) Set(sids []string) {
	if len(sids) == 0 {
		h.sids = nil
		h.delete = true
	} else {
		// Copy to avoid aliasing.
		h.sids = make([]string, len(sids))
		copy(h.sids, sids)
		h.delete = false
	}
	h.dirty = true
}

// Release persists changes (if any). It uses the ConcurrentMap's Upsert and
// RemoveCb callbacks – which run under the shard lock – to atomically
// compare the node's current value against oldSids (the snapshot at ReadIndex
// time). If they differ, a concurrent writer modified the node and
// ErrLockConflict is returned so the caller can retry.
func (h *memSessionIndex) Release() error {
	if !h.dirty {
		return nil
	}
	k := string(h.key)

	if h.delete {
		return h.releaseDelete(k)
	}
	return h.releaseUpdate(k)
}

// releaseDelete atomically removes the node only if its value hasn't changed
// since ReadIndex.
func (h *memSessionIndex) releaseDelete(k string) error {
	removed := h.idx.RemoveCb(k, func(key string, v []string, exists bool) bool {
		if !exists && len(h.oldSids) == 0 {
			return true // node never existed, nothing to do
		}
		if !slicesEqual(v, h.oldSids) {
			return false // concurrent modification
		}
		return true
	})
	if !removed {
		return index.ErrLockConflict
	}
	return nil
}

// releaseUpdate atomically swaps the node's value only if it hasn't changed
// since ReadIndex.
func (h *memSessionIndex) releaseUpdate(k string) error {
	conflict := false
	h.idx.Upsert(k, nil, func(exist bool, valueInMap []string, _ []string) []string {
		if !slicesEqual(valueInMap, h.oldSids) {
			conflict = true
			return valueInMap // unchanged
		}
		return h.sids
	})
	if conflict {
		return index.ErrLockConflict
	}
	return nil
}

// slicesEqual reports whether two string slices have the same elements in the
// same order. nil and empty are considered equal.
func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// memSessionIndexReadOnly implements index.SessionIndexReadOnly.
type memSessionIndexReadOnly struct {
	sids []string
}

// Get returns the list of session IDs for this index node.
func (h *memSessionIndexReadOnly) Get() []string {
	return h.sids
}

// memRawStoreReadOnly implements core.RawStoreReadOnly.
// It is a value-copy snapshot that cannot be type-asserted back to *MemStore,
// preventing callers from writing to another user's session.
type memRawStoreReadOnly struct {
	data map[interface{}]interface{}
	sid  string
}

// Get gets value by given key in session.
func (s *memRawStoreReadOnly) Get(key interface{}) interface{} {
	return s.data[key]
}

// ID returns current session ID.
func (s *memRawStoreReadOnly) ID() string {
	return s.sid
}

// ReadIndex acquires a writable handle for the index node identified by key.
// The ConcurrentMap's internal shard lock serialises concurrent access to the
// same key; the read-modify-write window is pure in-memory operations and
// therefore extremely short.
func (p *MemProvider) ReadIndex(key index.IndexKey) (index.SessionIndex, error) {
	sids, _ := p.idx.Get(string(key))
	// Copy the backing slice so the handle owns its data.
	sidsCopy := make([]string, len(sids))
	copy(sidsCopy, sids)
	// Also keep a separate copy as the CAS baseline.
	oldCopy := make([]string, len(sids))
	copy(oldCopy, sids)

	return &memSessionIndex{
		idx:     &p.idx,
		key:     key,
		sids:    sidsCopy,
		oldSids: oldCopy,
	}, nil
}

// PeekIndex returns a read-only handle for the index node.
// Must NOT acquire a lock — PeekIndex may be called from within a critical
// section. The ConcurrentMap's internal shard lock is brief and invisible
// to the caller, satisfying the lock-ordering constraint.
func (p *MemProvider) PeekIndex(key index.IndexKey) (index.SessionIndexReadOnly, error) {
	sids, _ := p.idx.Get(string(key))
	// Return a copy so the caller cannot mutate the ConcurrentMap's internal slice.
	sidsCopy := make([]string, len(sids))
	copy(sidsCopy, sids)

	return &memSessionIndexReadOnly{sids: sidsCopy}, nil
}

// Peek probes a regular session without side effects:
//  1. Does not create (unlike Read).
//  2. Does not renew (no lastAccess refresh).
//  3. Does not revive (expired sessions are reported as dead).
func (p *MemProvider) Peek(sid string, withData bool) (core.RawStoreReadOnly, bool, error) {
	// lastAccess is written by update under p.lock, and Peek runs on the GC
	// goroutine as well as on request goroutines, so the liveness check has to
	// happen while the lock is still held.
	p.lock.RLock()
	e, ok := p.data[sid]
	var s *MemStore
	if ok {
		s, ok = e.Value.(*MemStore)
	}
	if ok {
		ok = s.lastAccess.Unix()+p.maxLifetime >= time.Now().Unix()
	}
	p.lock.RUnlock()

	if !ok {
		return nil, false, nil
	}

	if !withData {
		return nil, true, nil
	}

	// Take a snapshot of the session data under the store's own lock.
	s.lock.RLock()
	dataCopy := make(map[interface{}]interface{}, len(s.data))
	for k, v := range s.data {
		dataCopy[k] = v
	}
	s.lock.RUnlock()

	return &memRawStoreReadOnly{data: dataCopy, sid: s.sid}, true, nil
}

// CreateAt returns the creation moment of a session.
// Units are UnixNano; larger value ⇒ created later.
func (p *MemProvider) CreateAt(sid string) (int64, error) {
	p.lock.RLock()
	e, ok := p.data[sid]
	p.lock.RUnlock()

	if !ok {
		return 0, nil
	}

	value, ok := e.Value.(*MemStore)
	if !ok {
		return 0, nil
	}

	return value.createdAt.UnixNano(), nil
}

// ScanIndexes walks all existing index nodes, calling fn with each IndexKey.
// fn is called outside any lock so it may safely call ReadIndex.
func (p *MemProvider) ScanIndexes(fn func(key index.IndexKey) bool) error {
	// Items() returns a snapshot map; we iterate it outside any lock.
	for key := range p.idx.Items() {
		if !fn(index.IndexKey(key)) {
			break
		}
	}
	return nil
}

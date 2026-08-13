// Copyright 2026 The Gitea Authors. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package index

import "gitea.com/go-chi/session/core"

// SessionIndexReadOnly is the read-only handle for an index node,
// returned by PeekIndex. It has no terminal method — the read path
// never acquires a lock, so there is nothing to release.
type SessionIndexReadOnly interface {
	// Get returns the list of session IDs associated with this index value.
	// A non-existent node returns an empty list (nil or len==0).
	Get() []string
}

// SessionIndex is the writable handle for an index node, returned by ReadIndex.
// It is under the provider's concurrency protection. Callers must call Release
// exactly once when done.
type SessionIndex interface {
	SessionIndexReadOnly

	// Set replaces the session ID list in memory. It does not persist.
	// Pass nil or empty to mark the node for deletion on Release.
	Set([]string)

	// Release ends this use:
	//   - If Set was called => persist (or delete the node) + release protection.
	//   - If Set was not called => release protection only, no write.
	// Returns ErrLockConflict when a concurrent modification is detected.
	Release() error
}

// ProviderSupportIndex extends Provider with index-node operations.
// Providers that support indexing must implement this interface.
type ProviderSupportIndex interface {
	core.Provider

	// Index storage structure description:
	// - Index nodes reuse the session storage structure, where key replaces sid and value replaces session data.
	//   Only sid lists are stored, not key-value pairs.
	// - Sid lists are recommended to be stored as newline-delimited strings to reduce memory usage and serialization overhead.
	// - Providers should choose appropriate methods to avoid conflicts between keys and sids, such as adding prefixes
	//   to keys, storing in subfolders, or other methods.
	// - Providers must ensure that operations between ReadIndex() and index.Release() are atomic, e.g. via locks,
	//   transactions, or other mechanisms.
	// - core.Provider.Count does not include index nodes, only session nodes.

	// ReadIndex acquires a writable handle for the index node identified by key,
	// under the provider's concurrency protection (mutex / transaction / CAS).
	// key is guaranteed to be a non-empty 64-char hex string (IndexKey).
	//
	// Must return a non-nil handle when err==nil. A non-existent node returns
	// an empty free handle that is only created on the first Set+Release.
	// Returns ErrLockConflict if the lock cannot be acquired.
	ReadIndex(key IndexKey) (SessionIndex, error)

	// PeekIndex returns a read-only handle for the index node.
	// Must NOT acquire any lock — it can be called from within a critical
	// section without introducing lock-ordering problems.
	// Same non-nil contract: a non-existent node returns a handle with Get()==nil.
	PeekIndex(key IndexKey) (SessionIndexReadOnly, error)

	// Peek probes a regular session without side effects:
	//   1. Does not create (unlike Read's "create if missing").
	//   2. Does not renew (no lastAccess / mtime / TTL refresh).
	//   3. Does not revive (expired records are not cleared or truncated).
	//
	// alive=false means sid does not exist OR has expired.
	// withData=true: returns a read-only snapshot of session data
	//   (store is nil when alive is false).
	// withData=false: only checks liveness; store is always nil.
	//
	// The returned store is handed to application code by ListStoreByIndexer.
	// Implementations must return a type that does NOT also satisfy
	// core.RawStore, otherwise a caller can type-assert its way back to Set /
	// Release and write to another user's session. Wrap the concrete store in a
	// dedicated read-only type rather than returning it directly.
	Peek(sid string, withData bool) (store core.RawStoreReadOnly, alive bool, err error)

	// CreateAt returns the creation moment of a session, used for
	// MaxIndexSize eviction ordering. Units are provider-specific;
	// the only contract is: larger value => created later.
	//
	// (0, nil)  => unknown (sid absent, record corrupt, or created
	//              before this feature was enabled). Sorted as oldest.
	// (0, err)  => probe failure. Sorted as newest (do not evict).
	CreateAt(sid string) (int64, error)

	// ScanIndexes walks all existing index nodes, calling fn with each
	// IndexKey (without any backend prefix). fn returning false stops
	// the iteration early.
	//
	// Constraints:
	//   1. Only index nodes, never regular session sids.
	//   2. Iteration order is unspecified; weakly consistent.
	//   3. fn must NOT be called while the implementation holds an internal
	//      lock (fn may call ReadIndex which also acquires a lock).
	//
	// Returns ErrIndexScanUnsupported when key enumeration is impossible
	// (memcache / couchbase).
	ScanIndexes(fn func(key IndexKey) bool) error
}

// RegenerateIDFn moves a session from oldsid to sid and returns the new store.
// It is core.Provider.Regenerate, passed in so the indexer can bracket it with
// index bookkeeping without depending on the manager.
type RegenerateIDFn func(oldsid, sid string) (core.RawStore, error)

// SessionIndexer manages session indexing: it maps an indexer data key
// (e.g. "uid") to lists of session IDs, enabling "list my devices" and
// "revoke a device" functionality.
//
// Implementations are safe for concurrent use. Every method is best-effort with
// respect to the index itself: a damaged or unavailable index is logged rather
// than propagated, because losing the ability to enumerate sessions must never
// cost a user the ability to use one. Errors are only returned for the
// caller's own mistakes (invalid index value, sid not owned) and for failures
// of the underlying session operation.
type SessionIndexer interface {
	// WrapRawStore returns store wrapped so that its Release syncs the index
	// with whatever indexer value the handler ended up leaving in the session.
	// The wrapper snapshots the current value immediately, so wrap before the
	// handler runs.
	WrapRawStore(store core.RawStore) core.RawStore

	// OnSessionStoreRelease is the body of the wrapper's Release. It persists
	// store, then reconciles the index against oldKey — the value store carried
	// when it was wrapped — and returns the key it now carries, which the
	// wrapper records so a repeated Release does not replay the update.
	//
	// store is the *wrapped* store, never the wrapper itself; implementations
	// call store.Release() and would otherwise recurse.
	//
	// The returned error is the one from persisting the session. Index
	// reconciliation is best-effort and only logged, so a caller that gets nil
	// knows the session is stored, not that the index is up to date. On a
	// persist failure oldKey is returned unchanged, since nothing moved.
	OnSessionStoreRelease(store core.RawStore, oldKey IndexKey) (IndexKey, error)

	// OnStart prepares a store loaded at the beginning of a request: it wraps it
	// and backfills a missing index entry. Call once per request.
	OnStart(store core.RawStore) core.RawStore

	// DestroySessionByID destroys sid, but only after confirming it belongs to
	// indexValue. Use this whenever sid originates from the client.
	//
	// Idempotent: a sid that is absent or expired returns nil, with any index
	// entry it left behind cleaned up. A live session owned by a different
	// indexValue returns ErrSessionNotOwned.
	DestroySessionByID(sid string, indexValue interface{}) error

	// OnRegenerateID runs regenerate and carries the index entry across from
	// oldsid to sid. The returned store is unwrapped.
	OnRegenerateID(oldsid, sid string, regenerate RegenerateIDFn) (sess core.RawStore, err error)

	// GC prunes expired sids from index nodes. Called by Manager.GC after the
	// provider's own GC, so that sessions dropped by that pass are visible as
	// dead here.
	GC()

	// DestroySidWithIndex handles both session destruction and index cleanup.
	// Peek before destroy ensures we can read the indexer value;
	// Read would truncate an expired file-backend session to 0 bytes.
	//
	// No ownership check is performed — this is the trusted path, used for
	// destroying the caller's own session (logout).
	DestroySidWithIndex(sid string) error

	// ListStoreByIndexer returns live, read-only sessions for indexValue.
	// Each one is verified to still carry indexValue before being returned, so
	// a stale index entry cannot leak another user's session. Entries that are
	// dead or mis-attributed are pruned in passing.
	//
	// The result is a snapshot: entries may expire moments after it is returned.
	ListStoreByIndexer(indexValue interface{}) ([]core.RawStoreReadOnly, error)
}

// SessionIndexerOptions configures the session indexer.
type SessionIndexerOptions struct {
	// EnableIndex enables the session index feature. Default is false.
	EnableIndex bool
	// Indexer is the data key used for indexing, e.g. "uid".
	// The index value (store.Get(Indexer)) is normalised + hashed into an
	// IndexKey internally.
	//
	// The value may be of any type, but it must be the SAME type everywhere:
	// the encoding behind IndexKey does not distinguish int 7 from string "7",
	// so a session stored under one and looked up under the other would share
	// an index node. See canonicalIndexString in key.go.
	Indexer interface{}
	// MaxIndexSize is the maximum number of sessions stored per index value.
	// Default is 100. When exceeded, the oldest session is evicted — evicting
	// means the session is destroyed, not merely unindexed, so this doubles as
	// a per-user concurrent-session limit.
	MaxIndexSize int
}

// SetDefaults fills in unset fields. It must be called before the options are
// handed to NewSessionIndexer: a MaxIndexSize of 0 is a literal cap of zero,
// which would trim every session straight back out of the index.
func (opt *SessionIndexerOptions) SetDefaults() {
	if opt.MaxIndexSize <= 0 {
		opt.MaxIndexSize = 100
	}
}

// Copyright 2026 The Gitea Authors. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package index

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"gitea.com/go-chi/session/core"
)

// ErrLockConflict indicates the index node was modified since ReadIndex,
// and the write has been rejected. Callers should retry the entire
// read-modify-write cycle. Use errors.Is to check.
var ErrLockConflict = errors.New("session: lock conflict")

// ErrIndexScanUnsupported indicates the provider cannot enumerate index nodes,
// so index GC scanning is skipped. Use errors.Is to check.
var ErrIndexScanUnsupported = errors.New("session: index scan unsupported")

// ErrInvalidIndexValue indicates the index value cannot be used
// (zero value, or a type that cannot be stably encoded like func/chan).
// Use errors.Is to check.
var ErrInvalidIndexValue = errors.New("session: invalid index value")

// ErrSessionNotOwned indicates the sid does not belong to the given
// indexValue, and DestroySessionByID has been rejected.
// Use errors.Is to check.
var ErrSessionNotOwned = errors.New("session: sid not owned by the given indexer value")

// containsSid checks whether sid is present in the list.
// The list is bounded by MaxIndexSize (default 100), so a linear scan is fine.
func containsSid(list []string, sid string) bool {
	for _, s := range list {
		if s == sid {
			return true
		}
	}
	return false
}

// subtractSids returns (list \ drop, removed), preserving original order.
// drop may be nil (treated as empty).
func subtractSids(list []string, drop map[string]struct{}) (kept, removed []string) {
	kept = make([]string, 0, len(list))
	for _, s := range list {
		if _, ok := drop[s]; ok {
			removed = append(removed, s)
			continue
		}
		kept = append(kept, s)
	}
	return kept, removed
}

// sameSids reports whether two slices contain the same sids in the same order.
func sameSids(a, b []string) bool {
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

// sessionIndexer is the default SessionIndexer implementation. It holds no
// state of its own beyond configuration (gcCursor aside) — every index node
// lives in the provider, so a single instance is safe for concurrent use by
// as many request goroutines as the server runs.
//
// All mutations follow the same three-phase shape:
//
//	Phase A — lock-free preparation: PeekIndex / Peek / CreateAt probes that
//	          decide *what* should change. May be stale by the time it is used;
//	          treated as a hint only, never as the write baseline.
//	Phase B — critical section: ReadIndex ... Set ... Release. Pure in-memory
//	          set arithmetic over the list the provider just handed us, so the
//	          window is as short as possible and no backend I/O happens inside.
//	Phase C — post-lock side effects: destroying evicted sessions, which must
//	          not happen while the index node is held.
type sessionIndexer struct {
	Indexer      interface{} // the data key, e.g. "uid"
	MaxIndexSize int

	Provider ProviderSupportIndex

	// gcMu serialises GC passes and protects gcCursor. GC is reachable both
	// from the manager's timer goroutine and from Store.GC in a handler, and
	// two passes running at once would only duplicate each other's work.
	gcMu     sync.Mutex
	gcCursor int
}

// NewSessionIndexer returns a SessionIndexer backed by provider.
//
// options is normalised with SetDefaults first, so a zero MaxIndexSize means
// "use the default cap" rather than a literal cap of zero — the latter would
// trim every session straight back out of the index and silently disable
// indexing altogether.
func NewSessionIndexer(options SessionIndexerOptions, provider ProviderSupportIndex) SessionIndexer {
	options.SetDefaults() // options is a copy; this cannot affect the caller

	return &sessionIndexer{
		Indexer:      options.Indexer,
		MaxIndexSize: options.MaxIndexSize,
		Provider:     provider,
	}
}

// indexKeyOf reads the indexer value from a session store and normalises it
// into an IndexKey. Returns ("", nil) for zero values (session does not
// participate in indexing).
func (si *sessionIndexer) indexKeyOf(store core.RawStoreReadOnly) (IndexKey, error) {
	raw := store.Get(si.Indexer)
	if isIndexZero(raw) {
		return "", nil
	}
	return IndexKeyOf(raw)
}

// indexLockMaxRetries bounds how many times a read-modify-write cycle is
// replayed after ErrLockConflict before giving up. Conflicts are expected to be
// rare (they need two writers on the same index value at the same instant), so
// a small fixed budget is enough and keeps a request from stalling.
const indexLockMaxRetries = 3

// withIndexLock runs fn inside the provider's critical section for key,
// retrying the whole read-modify-write cycle on ErrLockConflict.
//
// fn receives a freshly read node and must base its result on node.Get() —
// never on a list read before the lock was taken — because a retry has to see
// the winning writer's state. fn must not call back into the provider (the
// lock may not be reentrant) and must not call node.Release() itself.
//
// The node is released exactly once per attempt, including when fn fails; note
// that Release still persists whatever fn had already Set, so fn should only
// Set once it is certain it will return nil.
func (si *sessionIndexer) withIndexLock(
	key IndexKey,
	fn func(node SessionIndex) error,
) error {
	var lastErr error
	for i := 0; i < indexLockMaxRetries; i++ {
		node, err := si.Provider.ReadIndex(key)
		if err != nil {
			if errors.Is(err, ErrLockConflict) {
				lastErr = err
				time.Sleep(5 * time.Millisecond)
				continue
			}
			return err
		}

		err = func() (err error) {
			defer func() {
				relErr := node.Release()
				if err == nil {
					err = relErr
				}
			}()
			return fn(node)
		}()

		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrLockConflict) {
			return err
		}
		lastErr = err
	}
	return fmt.Errorf("session(indexer): %s: %w", key, lastErr)
}

// deadSidsOf probes which of sids no longer resolve to a live session.
// This is phase A work: it is lock-free and does one Peek per sid, so it must
// stay outside any critical section. A probe error is treated as "assume
// alive" — dropping an entry we could not verify would silently unlink a
// healthy session from its index.
func (si *sessionIndexer) deadSidsOf(sids []string) map[string]struct{} {
	dead := make(map[string]struct{})
	for _, sid := range sids {
		_, alive, err := si.Provider.Peek(sid, false)
		if err != nil {
			log.Printf("session(indexer): peek %s: %v", sid, err)
			continue
		}
		if !alive {
			dead[sid] = struct{}{}
		}
	}
	return dead
}

// indexEvictionPlan is the phase A verdict on an index node: which entries can
// be unlinked for free because they are already dead, and which live sessions
// have to be destroyed to get back under MaxIndexSize. Both are advisory — the
// critical section re-checks them against the list it actually reads.
type indexEvictionPlan struct {
	dead  map[string]struct{} // confirmed dead, just remove from index
	evict map[string]struct{} // alive but over cap, destroy in phase C
}

// planEviction computes which sids to drop (dead or over-cap) before adding
// a new sid. This runs outside the critical section; all backend I/O is here.
func (si *sessionIndexer) planEviction(cur []string, adding string) indexEvictionPlan {
	plan := indexEvictionPlan{
		dead:  make(map[string]struct{}),
		evict: make(map[string]struct{}),
	}

	type candidate struct {
		sid   string
		order int
		at    int64
	}
	cands := make([]candidate, 0, len(cur))

	for i, sid := range cur {
		if sid == adding {
			continue // never evict the sid being added
		}

		_, alive, err := si.Provider.Peek(sid, false)
		if err != nil {
			log.Printf("session(indexer): peek %s: %v", sid, err)
			continue // conservative: keep it
		}
		if !alive {
			plan.dead[sid] = struct{}{}
			continue // dead entries are the cheapest to drop
		}

		at, err := si.Provider.CreateAt(sid)
		if err != nil {
			log.Printf("session(indexer): createAt %s: %v", sid, err)
			continue // can't judge age => treat as newest, don't evict
		}
		cands = append(cands, candidate{sid: sid, order: i, at: at})
	}

	// After removing dead entries, are we still over the cap?
	newCount := len(cur) - len(plan.dead)
	if !containsSid(cur, adding) {
		newCount++
	}
	over := newCount - si.MaxIndexSize
	if over <= 0 {
		return plan
	}

	// Sort by creation time ascending (oldest first);
	// at==0 ("unknown") naturally sorts first.
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].at != cands[j].at {
			return cands[i].at < cands[j].at
		}
		return cands[i].order < cands[j].order
	})

	if over > len(cands) {
		log.Printf("session(indexer): need to evict %d but only %d judgeable candidates, cap exceeded temporarily", over, len(cands))
		over = len(cands)
	}
	for _, c := range cands[:over] {
		plan.evict[c.sid] = struct{}{}
	}
	return plan
}

// addSidToIndex registers sid under key, reading the current list itself.
func (si *sessionIndexer) addSidToIndex(sid string, key IndexKey) error {
	return si.addSidToIndexHinted(sid, key, nil)
}

// addSidToIndexHinted registers sid in the index node for key.
// hint is an optional pre-read list (from outside the lock) used only for
// the fast-path check; it is never used as the write baseline (§0.3②).
func (si *sessionIndexer) addSidToIndexHinted(sid string, key IndexKey, hint []string) error {
	// ---- Phase A: lock-free preparation
	cur := hint
	if cur == nil {
		snapshot, err := si.Provider.PeekIndex(key)
		if err != nil {
			return err
		}
		cur = snapshot.Get()
	}

	// Fast path: already registered and not over cap.
	if containsSid(cur, sid) && len(cur) <= si.MaxIndexSize {
		return nil
	}

	// Only pay the O(N) Peek+CreateAt cost when we're about to exceed the cap.
	var plan indexEvictionPlan
	if len(cur)+1 > si.MaxIndexSize {
		plan = si.planEviction(cur, sid)
	}

	// ---- Phase B: critical section (pure in-memory set operations) ----
	var destroy []string
	err := si.withIndexLock(key, func(node SessionIndex) error {
		destroy = nil // reset on retry

		cur2 := node.Get()

		// Remove dead entries first (no destroy needed), then over-cap entries.
		next, _ := subtractSids(cur2, plan.dead)
		next, evicted := subtractSids(next, plan.evict)
		destroy = append(destroy, evicted...)

		if !containsSid(next, sid) {
			next = append(next, sid) // append to tail ≈ insertion order
		}

		// Fallback: the plan was computed from a stale snapshot, so concurrent
		// adds may still leave us over the cap. Trim from the head, which is the
		// closest thing to FIFO the list gives us without another round of
		// CreateAt probes inside the lock. This is the hard cap — planEviction
		// is only an optimisation, this loop is what actually bounds the list.
		//
		// sid is skipped: the whole point of this call is to register it, and
		// trimming it here would unindex the session the caller is currently
		// serving while leaving it alive and unreachable. The loop still
		// terminates — every iteration either drops an entry or steps past the
		// one occurrence of sid.
		for i := 0; len(next) > si.MaxIndexSize && i < len(next); {
			if next[i] == sid {
				i++
				continue
			}
			log.Printf("session(indexer): %s: still over cap after lock, dropping %s", key, next[i])
			destroy = append(destroy, next[i])
			next = append(next[:i], next[i+1:]...)
		}

		if sameSids(next, cur2) {
			return nil // unchanged => Release won't flush
		}
		node.Set(next)
		return nil
	})
	if err != nil {
		return err
	}

	// ---- Phase C: destroy evicted (still-alive) sessions outside the lock ----
	// Never inside: Destroy is backend I/O and, for some providers, may want the
	// same lock the index node is holding.
	for _, victim := range destroy {
		if victim == sid {
			// Unreachable: planEviction excludes the sid being added and the
			// trim loop skips it. Kept so that a future change to either cannot
			// quietly turn "register this session" into "destroy it".
			continue
		}
		if err := si.Provider.Destroy(victim); err != nil {
			log.Printf("session(indexer): destroy evicted %s: %v", victim, err)
		}
	}
	return nil
}

// removeSidFromIndex unlinks sid from the index node for key. It does not
// touch the session itself. Removing the last entry deletes the node.
func (si *sessionIndexer) removeSidFromIndex(sid string, key IndexKey) error {
	// ---- Phase A: fast path outside lock ----
	snapshot, err := si.Provider.PeekIndex(key)
	if err != nil {
		return err
	}
	if !containsSid(snapshot.Get(), sid) {
		return nil // nothing to do, and avoids creating a ghost node
	}

	// ---- Phase B: critical section ----
	drop := map[string]struct{}{sid: {}}
	return si.withIndexLock(key, func(node SessionIndex) error {
		cur, removed := subtractSids(node.Get(), drop)
		if len(removed) == 0 {
			return nil // already removed by someone else
		}
		node.Set(cur) // empty => node deleted on Release
		return nil
	})
}

// pruneIndexEntries removes drop from the index node for key, deleting the node
// once it is empty. The caller is responsible for having established that every
// sid in drop really is unlinkable — this is only the critical section.
func (si *sessionIndexer) pruneIndexEntries(key IndexKey, drop map[string]struct{}) error {
	if len(drop) == 0 {
		return nil
	}

	return si.withIndexLock(key, func(node SessionIndex) error {
		next, removed := subtractSids(node.Get(), drop)
		if len(removed) == 0 {
			return nil
		}
		node.Set(next) // empty => node deleted on Release
		return nil
	})
}

// pruneIndex lazily removes sids that no longer resolve to a live session from
// the index node for key, deleting the node once it is empty. Sessions expire
// on their own schedule and providers do not notify us, so this is how expired
// entries eventually leave the index.
//
// This is the GC path, so it deliberately probes liveness only (Peek without
// data): reading every session's contents for every node would make a GC pass
// far more expensive. Entries that are alive but no longer carry this index
// value are therefore NOT caught here — ListStoreByIndexer handles those, where
// the session data has already been read and the check costs nothing.
func (si *sessionIndexer) pruneIndex(key IndexKey) error {
	// ---- Phase A: lock-free probe ----
	snapshot, err := si.Provider.PeekIndex(key)
	if err != nil {
		return err
	}
	cur := snapshot.Get()
	if len(cur) == 0 {
		return nil
	}

	// ---- Phase B: critical section ----
	return si.pruneIndexEntries(key, si.deadSidsOf(cur))
}

// ensureIndexed makes sure the sid of an already-loaded session is registered
// under its current indexer value. It repairs sessions that were written while
// the index was disabled, or whose index entry was lost, and it is a no-op for
// the common case where the entry is already there — which is why the fast path
// is a lock-free PeekIndex.
func (si *sessionIndexer) ensureIndexed(store core.RawStoreReadOnly) error {
	key, err := si.indexKeyOf(store)
	if err != nil {
		return err
	}
	if key.IsZero() {
		return nil
	}
	sid := store.ID()

	// Fast path: PeekIndex is lock-free.
	snapshot, err := si.Provider.PeekIndex(key)
	if err != nil {
		return err
	}
	sids := snapshot.Get()
	if containsSid(sids, sid) {
		return nil
	}

	// Slow path: lock and register. Pass sids as hint to avoid a duplicate read.
	return si.addSidToIndexHinted(sid, key, sids)
}

// OnStart wraps a session store loaded at the start of a request and repairs
// its index entry if it is missing. Index failures are logged, not returned:
// a broken index must not stop a user from being served.
func (si *sessionIndexer) OnStart(store core.RawStore) core.RawStore {
	store = si.WrapRawStore(store)

	if err := si.ensureIndexed(store); err != nil {
		log.Printf("session(indexer): ensure indexed: %v", err)
	}

	return store
}

// sessionOwnership is the verdict of checkSessionOwnership. It is a tri-state
// rather than a bool because "the session is gone" and "the session belongs to
// somebody else" must not be conflated: the first is a success for an
// idempotent destroy, the second is a refusal.
type sessionOwnership int

const (
	// ownershipGone means sid does not exist or has already expired.
	ownershipGone sessionOwnership = iota
	// ownershipMatch means sid is alive and carries the expected index value.
	ownershipMatch
	// ownershipMismatch means sid is alive but carries a different index value
	// (including none at all, i.e. an anonymous session).
	ownershipMismatch
)

// checkSessionOwnership reports whether sid may be acted on for key.
// This is the authorisation gate for DestroySessionByID: without it, any caller
// who learns a sid could revoke a session belonging to somebody else.
//
// A probe failure is returned as an error rather than reported as
// ownershipGone, so that a transient backend outage cannot turn a destroy into
// a silent no-op.
//
// The check is inherently TOCTOU — the session could change owner between here
// and the destroy — but the window is small and the worst case is destroying a
// session that had just been re-assigned.
func (si *sessionIndexer) checkSessionOwnership(sid string, key IndexKey) (sessionOwnership, error) {
	store, alive, err := si.Provider.Peek(sid, true)
	if err != nil {
		return ownershipGone, err
	}
	if !alive {
		return ownershipGone, nil
	}

	// A session whose stored value cannot be encoded cannot be verified either;
	// refuse rather than guess.
	actualKey, err := si.indexKeyOf(store)
	if err != nil {
		return ownershipGone, err
	}
	if actualKey != key {
		return ownershipMismatch, nil
	}

	return ownershipMatch, nil
}

// DestroySidWithIndex destroys sid and unlinks it from its index node.
// It performs no ownership check — callers that accept a sid from an untrusted
// source must go through DestroySessionByID instead.
//
// The indexer value has to be read *before* the destroy, since afterwards there
// is nothing left to read it from. Once the session is gone the call reports
// success even if the index update fails: the session is what matters, and a
// leftover entry is cleaned up by the next prune.
func (si *sessionIndexer) DestroySidWithIndex(sid string) error {
	// ---- Step 1: read indexer value before destroying ----
	var (
		key IndexKey
		err error
	)

	store, alive, err := si.Provider.Peek(sid, true)
	if err != nil {
		log.Printf("session(indexer): peek %s: %v", sid, err)
		key = ""
	}

	if alive {
		key, err = si.indexKeyOf(store)
		if err != nil {
			log.Printf("session(indexer): invalid index value on destroy %s (%T): %v", sid, store, err)
			key = ""
		}
	}

	// ---- Step 2: destroy the session ----
	if err := si.Provider.Destroy(sid); err != nil {
		return err
	}

	// ---- Step 3: remove the index entry ----
	if !key.IsZero() {
		if err := si.removeSidFromIndex(sid, key); err != nil {
			log.Printf("session(indexer): remove %s from %s: %v", sid, key, err)
		}
	}

	return nil
}

// OnRegenerateID moves the index entry from oldsid to sid across a session ID
// rotation, calling regenerate to do the actual move.
//
// The returned store is *not* wrapped — the caller decides whether the new
// store lives on past this call and needs index syncing on Release (see
// session.RegenerateSession). The index is repaired best-effort afterwards:
// once regenerate has succeeded the caller holds a valid new session, so an
// index hiccup must not turn into a failed request.
func (si *sessionIndexer) OnRegenerateID(oldsid, sid string, regenerate RegenerateIDFn) (sess core.RawStore, err error) {
	// Read old indexer value before regeneration (Peek, not Read —
	// Read would truncate an expired file-backend session, losing the value).
	var oldKey IndexKey

	if store, alive, err := si.Provider.Peek(oldsid, true); err == nil && alive {
		if k, err := si.indexKeyOf(store); err != nil {
			log.Printf("session(indexer): invalid index value on regenerate %s: %v", oldsid, err)
		} else {
			oldKey = k
		}
	}

	sess, err = regenerate(oldsid, sid)
	if err != nil {
		return nil, err
	}

	// Sync index: remove old sid, add new sid (two separate critical sections).
	if !oldKey.IsZero() {
		if err := si.removeSidFromIndex(oldsid, oldKey); err != nil {
			log.Printf("session(indexer): remove %s on regenerate: %v", oldsid, err)
		}
		if err := si.addSidToIndex(sid, oldKey); err != nil {
			log.Printf("session(indexer): add %s on regenerate: %v", sid, err)
		}
	}

	return sess, nil
}

// DestroySessionByID destroys sid after verifying it belongs to indexValue.
// This is the entry point for "revoke this device" flows, where sid comes from
// the client and must never be trusted on its own.
//
// It is idempotent: a sid that no longer exists, or has already expired, is
// reported as success — the caller asked for that session to be gone, and it
// is. Only a session that is alive and owned by somebody else is refused, with
// ErrSessionNotOwned.
func (si *sessionIndexer) DestroySessionByID(sid string, indexValue interface{}) error {
	key, err := IndexKeyOf(indexValue)
	if err != nil {
		return fmt.Errorf("session: invalid indexValue: %w", err)
	}

	owner, err := si.checkSessionOwnership(sid, key)
	if err != nil {
		return err
	}

	switch owner {
	case ownershipMismatch:
		return ErrSessionNotOwned

	case ownershipGone:
		// Nothing left to destroy, but the index may still list it. Drop that
		// entry so the caller's session list stops showing a session it just
		// tried to revoke. Safe to do with the caller-supplied key: it only
		// touches that one node, and only for a sid that is already dead.
		if err := si.removeSidFromIndex(sid, key); err != nil {
			log.Printf("session(indexer): remove stale %s from %s: %v", sid, key, err)
		}
		return nil
	}

	return si.DestroySidWithIndex(sid)
}

// SessionIndexerStoreWrapper wraps a RawStore to track index changes
// across a request lifecycle.
//
// It exists because the indexer value is not known when a session is created —
// the handler sets it (login) or clears it (logout) partway through the
// request. Capturing the value at wrap time and comparing it at Release is what
// turns those writes into index updates without the handler knowing about the
// index at all.
type SessionIndexerStoreWrapper struct {
	core.RawStore

	Indexer SessionIndexer

	// oldKey is the IndexKey from when the session was first loaded
	// (or "" if it did not participate in indexing).
	// It is a plain string so == is safe and cheap.
	oldKey IndexKey
}

// WrapRawStore creates a wrapper that will sync the index on Release.
func (si *sessionIndexer) WrapRawStore(store core.RawStore) core.RawStore {
	wrap := &SessionIndexerStoreWrapper{
		RawStore: store,
		Indexer:  si,
	}
	key, err := si.indexKeyOf(store)
	if err != nil {
		log.Printf("session(indexer): invalid index value on wrap %s (%T): %v",
			store.ID(), store.Get(si.Indexer), err)
	}
	wrap.oldKey = key
	return wrap
}

// Release hands the session to the indexer, which persists it and reconciles
// the index, then records the resulting key so a second Release is a no-op.
//
// The wrapper holds no logic of its own: everything happens in
// OnSessionStoreRelease, so the exported wrapper works with any SessionIndexer
// implementation rather than only the one in this package.
func (sw *SessionIndexerStoreWrapper) Release() error {
	// Pass the wrapped store, not sw: OnSessionStoreRelease releases what it is
	// given, and handing it sw would recurse straight back into this method.
	newKey, err := sw.Indexer.OnSessionStoreRelease(sw.RawStore, sw.oldKey)
	sw.oldKey = newKey
	return err
}

// OnSessionStoreRelease persists store and reconciles the index against the
// value it carried when it was wrapped. See the SessionIndexer interface for
// the contract.
//
// The comparison against oldKey is what turns a plain session write into an
// index update: a login (""->uid), a logout (uid->"") and a re-login as
// somebody else (uidA->uidB) all fall out of the same two-step remove/add.
//
// Ordering matters: the session data is persisted *first*, and the index is
// only touched once that succeeded. The index is a derived cache, so an index
// that lags the data is repairable (ensureIndexed re-adds, pruneIndex drops
// stale entries); an index that points at data which never landed is not. This
// also closes the window where a brand-new session appeared in the index before
// it existed in storage.
func (si *sessionIndexer) OnSessionStoreRelease(store core.RawStore, oldKey IndexKey) (IndexKey, error) {
	// Read the indexer value before Release — afterwards the store may have
	// been handed back to the provider and is no longer ours to read.
	sid := store.ID()
	newKey, err := si.indexKeyOf(store)
	if err != nil {
		log.Printf("session(indexer): invalid index value on release %s: %v", sid, err)
		newKey = ""
	}

	if err := store.Release(); err != nil {
		// Nothing was persisted, so leave the index — and the caller's notion of
		// the current key — describing the last state that was.
		return oldKey, err
	}

	if oldKey == newKey {
		return newKey, nil
	}

	if !oldKey.IsZero() {
		if err := si.removeSidFromIndex(sid, oldKey); err != nil {
			log.Printf("session(indexer): remove %s from %s: %v", sid, oldKey, err)
		}
	}
	if !newKey.IsZero() {
		if err := si.addSidToIndex(sid, newKey); err != nil {
			log.Printf("session(indexer): add %s to %s: %v", sid, newKey, err)
		}
	}

	// Index failures above are logged, not returned: the session is safely
	// stored, so the request should not fail over a stale cache entry.
	return newKey, nil
}

// ListStoreByIndexer returns the session list for a given raw index value
// (e.g. a uid). Results are read-only — callers cannot write or revive them.
//
// Every listed session is re-checked against the session data itself before it
// is handed out. The index is a cache and can go stale — index updates in
// Release and OnRegenerateID are best-effort and only logged on failure — so a
// node may still name a session that has since moved to a different index
// value. Returning such a session would hand one user another user's data.
func (si *sessionIndexer) ListStoreByIndexer(indexValue interface{}) ([]core.RawStoreReadOnly, error) {
	key, err := IndexKeyOf(indexValue)
	if err != nil {
		return nil, err
	}

	// PeekIndex is lock-free; non-existent node returns an empty handle.
	snapshot, err := si.Provider.PeekIndex(key)
	if err != nil {
		return nil, err
	}
	sids := snapshot.Get()

	stores := make([]core.RawStoreReadOnly, 0, len(sids))
	drop := make(map[string]struct{})
	for _, sid := range sids {
		s, alive, err := si.Provider.Peek(sid, true)
		if err != nil {
			log.Printf("session(indexer): peek %s: %v", sid, err)
			continue // probe failure: withhold, but do not unlink on a guess
		}
		if !alive {
			drop[sid] = struct{}{}
			continue
		}

		// The session data is authoritative, the index is not.
		actual, err := si.indexKeyOf(s)
		if err != nil {
			// Cannot verify ownership; withhold it, but leave the entry in
			// place rather than unlinking on the strength of a decode failure.
			log.Printf("session(indexer): invalid index value on list %s: %v", sid, err)
			continue
		}
		if actual != key {
			log.Printf("session(indexer): %s no longer belongs to %s, unlinking", sid, key)
			drop[sid] = struct{}{}
			continue
		}

		stores = append(stores, s)
	}

	// Lazy cleanup: drop the entries we just proved wrong. Doing it here rather
	// than in GC keeps it free — the session data was read above anyway.
	if err := si.pruneIndexEntries(key, drop); err != nil {
		log.Printf("session(indexer): prune %s: %v", key, err)
	}
	return stores, nil
}

// indexGCMaxNodes caps how many index nodes a single GC pass prunes. Pruning a
// node costs one Peek per sid it holds, so an uncapped pass over a large
// deployment would be O(nodes x MaxIndexSize) backend round-trips.
const indexGCMaxNodes = 1000

// GC scans index nodes, removes stale sids, and deletes nodes that become
// empty. Called by Manager.GC after session GC.
//
// Only a window of indexGCMaxNodes nodes is pruned per pass; gcCursor advances
// so that later passes reach further into the set, and resets once a pass comes
// up short. Because ScanIndexes order is unspecified, this is a rotation
// heuristic and not a guarantee that every node is eventually visited — nodes
// are also pruned lazily by ListStoreByIndexer, which is what keeps the ones
// users actually look at clean.
func (si *sessionIndexer) GC() {
	si.gcMu.Lock()
	defer si.gcMu.Unlock()

	var keys []IndexKey
	skip := si.gcCursor
	err := si.Provider.ScanIndexes(func(key IndexKey) bool {
		if skip > 0 {
			skip--
			return true
		}
		keys = append(keys, key)
		return len(keys) < indexGCMaxNodes
	})
	switch {
	case errors.Is(err, ErrIndexScanUnsupported):
		return // memcache / couchbase rely on backend LRU
	case err != nil:
		log.Printf("session(indexer): scan indexes: %v", err)
		return
	}

	if len(keys) < indexGCMaxNodes {
		si.gcCursor = 0
	} else {
		si.gcCursor += len(keys)
	}

	for _, key := range keys {
		if err := si.pruneIndex(key); err != nil {
			log.Printf("session(indexer): gc prune %s: %v", key, err)
		}
	}
}

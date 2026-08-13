// Copyright 2026 The Gitea Authors. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package core

import "net/http"

// Provider is the interface that provides session manipulations.
type Provider interface {
	// Init initializes session provider.
	Init(gclifetime int64, config string) error
	// Read returns raw session store by session ID.
	Read(sid string) (RawStore, error)
	// Exist returns true if session with given ID exists.
	Exist(sid string) (bool, error)
	// Destroy deletes a session by session ID.
	Destroy(sid string) error
	// Regenerate regenerates a session store from old session ID to new one.
	Regenerate(oldsid, sid string) (RawStore, error)
	// Count counts and returns number of sessions.
	Count() (int, error)
	// GC calls GC to clean expired sessions.
	GC()
}

// RawStoreReadOnly is the read-only subset of RawStore.
// It exposes only Get and ID — no Set, Delete, Flush, or Release.
// Used for "view someone else's session" scenarios (ListStoreByIndexer, Peek)
// where writing or reviving must be prevented at the type level.
type RawStoreReadOnly interface {
	// Get gets value by given key in session.
	Get(interface{}) interface{}
	// ID returns current session ID.
	ID() string
}

// RawStore is the interface that operates the session data.
type RawStore interface {
	RawStoreReadOnly

	// Set sets value to given key in session.
	Set(interface{}, interface{}) error
	// Delete deletes a key from session.
	Delete(interface{}) error
	// Release releases session resource and save data to provider.
	Release() error
	// Flush deletes all session data.
	Flush() error
}

// Store is the interface that contains all data for one session process with specific ID.
type Store interface {
	RawStore
	// Read returns raw session store by session ID.
	Read(string) (RawStore, error)
	// Destroy deletes a session.
	Destroy(http.ResponseWriter, *http.Request) error
	// RegenerateID regenerates a session store from old session ID to new one.
	RegenerateID(http.ResponseWriter, *http.Request) (RawStore, error)
	// Count counts and returns number of sessions.
	Count() (int, error)
	// GC calls GC to clean expired sessions.
	GC()

	// ListStoreByIndexer returns the session list for a given index value
	// (e.g. a uid). The parameter can be any type; it is normalised + hashed
	// into an IndexKey internally. Returns read-only handles only.
	//
	// Each returned session is verified to actually carry indexValue, so a
	// stale index entry cannot expose another user's session.
	//
	// Requires EnableIndex=true and a registered Indexer; returns an error
	// if index is not configured.
	ListStoreByIndexer(indexValue interface{}) ([]RawStoreReadOnly, error)

	// DestroySessionByID destroys the session identified by sid and removes its
	// index entry. It does not touch cookies — the sid comes from the caller
	// (typically from ListStoreByIndexer's ID()).
	//
	// Semantics:
	//   - Idempotent: returns nil if sid does not exist or is already expired.
	//   - A live session belonging to a different index value is refused with
	//     index.ErrSessionNotOwned; sid alone is never enough to revoke a
	//     session.
	//   - Invalid sid (length / charset) returns an error immediately.
	//   - Index removal failure is logged but does not block the call.
	DestroySessionByID(sid string, indexValue interface{}) error
}

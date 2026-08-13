// Copyright 2026 The Gitea Authors. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"gitea.com/go-chi/session/core"
	"gitea.com/go-chi/session/index"
)

// reservedCreateAtKey is stored in session data to persist creation time.
const reservedCreateAtKey = "__create_at__"

// fileSessionIndex implements index.SessionIndex.
type fileSessionIndex struct {
	fl      *flock.Flock // holds exclusive lock; Unlock on Release
	path    string       // index file path
	sids    []string
	oldSids []string
	dirty   bool
	del     bool
}

func (h *fileSessionIndex) Get() []string { return h.sids }

func (h *fileSessionIndex) Set(sids []string) {
	if len(sids) == 0 {
		h.sids = nil
		h.del = true
	} else {
		h.sids = make([]string, len(sids))
		copy(h.sids, sids)
		h.del = false
	}
	h.dirty = true
}

func (h *fileSessionIndex) Release() error {
	defer h.fl.Unlock()
	if !h.dirty {
		return nil
	}
	if h.del {
		return os.Remove(h.path)
	}
	// Write to temp file then rename atomically.
	tmpPath := h.path + ".tmp"
	content := strings.Join(h.sids, "\n")
	if len(content) > 0 {
		content += "\n"
	}
	if err := os.WriteFile(tmpPath, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(tmpPath, h.path)
}

// fileSessionIndexReadOnly implements index.SessionIndexReadOnly.
type fileSessionIndexReadOnly struct {
	sids []string
}

func (h *fileSessionIndexReadOnly) Get() []string { return h.sids }

// fileRawStoreReadOnly implements core.RawStoreReadOnly.
type fileRawStoreReadOnly struct {
	data map[interface{}]interface{}
	sid  string
}

func (s *fileRawStoreReadOnly) Get(key interface{}) interface{} { return s.data[key] }
func (s *fileRawStoreReadOnly) ID() string                      { return s.sid }

func (p *FileProvider) indexRoot() string {
	return filepath.Join(p.rootPath, "__index__")
}

func (p *FileProvider) indexFilepath(key string) string {
	return filepath.Join(p.indexRoot(), string(key[0]), string(key[1]), key)
}

// parseSids splits newline-delimited content into a slice,
// dropping empty lines.
func parseSids(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	raw := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	// Filter empty strings (trailing newline, etc.)
	sids := make([]string, 0, len(raw))
	for _, s := range raw {
		if s != "" {
			sids = append(sids, s)
		}
	}
	return sids
}

// ReadIndex acquires a writable handle for the index node identified by key,
// protected by an exclusive file lock via github.com/gofrs/flock.
func (p *FileProvider) ReadIndex(key index.IndexKey) (index.SessionIndex, error) {
	path := p.indexFilepath(string(key))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}

	// flock.New creates the file if missing and acquires an exclusive lock.
	// The lock is blocking — callers that would conflict simply wait.
	fl := flock.New(path)
	if err := fl.Lock(); err != nil {
		return nil, err
	}

	// Read content through a separate fd. The flock lock is advisory,
	// so a plain os.ReadFile is safe while the lock is held.
	data, err := os.ReadFile(path)
	if err != nil {
		fl.Unlock()
		return nil, err
	}

	sids := parseSids(data)
	sidsCopy := make([]string, len(sids))
	copy(sidsCopy, sids)
	oldCopy := make([]string, len(sids))
	copy(oldCopy, sids)

	return &fileSessionIndex{
		fl:      fl,
		path:    path,
		sids:    sidsCopy,
		oldSids: oldCopy,
	}, nil
}

// PeekIndex returns a read-only handle for the index node.
// Must NOT acquire any lock.
func (p *FileProvider) PeekIndex(key index.IndexKey) (index.SessionIndexReadOnly, error) {
	path := p.indexFilepath(string(key))
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &fileSessionIndexReadOnly{}, nil
		}
		return nil, err
	}
	sids := parseSids(data)
	return &fileSessionIndexReadOnly{sids: sids}, nil
}

// Peek probes a regular session without side effects:
//  1. Does not create (no os.Create).
//  2. Does not renew (no os.Chtimes).
//  3. Does not revive (expired records are not truncated).
func (p *FileProvider) Peek(sid string, withData bool) (core.RawStoreReadOnly, bool, error) {
	filename := p.filepath(sid)
	stat, err := os.Lstat(filename)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !stat.Mode().IsRegular() {
		return nil, false, fmt.Errorf("session file %s is not a regular file", filename)
	}

	alive := (stat.ModTime().Unix() + p.maxlifetime) >= time.Now().Unix()
	if !alive || !withData {
		return nil, alive, nil
	}

	return p.readRawStoreReadOnly(filename, sid)
}

// readRawStoreReadOnly reads and decodes a session file, returning a
// read-only snapshot. Reserved keys are stripped from the data.
func (p *FileProvider) readRawStoreReadOnly(filename, sid string) (core.RawStoreReadOnly, bool, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, false, err
	}
	if len(data) == 0 {
		return &fileRawStoreReadOnly{sid: sid, data: make(map[interface{}]interface{})}, true, nil
	}

	kv, err := DecodeGob(data)
	if err != nil {
		return nil, false, nil // corrupt file → treat as dead
	}
	_ = extractReservedKeys(kv)

	return &fileRawStoreReadOnly{sid: sid, data: kv}, true, nil
}

// extractReservedKeys removes implementation-reserved keys from the map
// and returns the creation timestamp (0 if absent).
func extractReservedKeys(kv map[interface{}]interface{}) int64 {
	v, ok := kv[reservedCreateAtKey]
	delete(kv, reservedCreateAtKey)
	if !ok {
		return 0
	}
	if t, ok := v.(int64); ok {
		return t
	}
	return 0
}

// CreateAt returns the creation moment of a session.
// It reads the reserved key from the session file content.
// Returns (0, nil) when the file doesn't exist or lacks the key.
func (p *FileProvider) CreateAt(sid string) (int64, error) {
	filename := p.filepath(sid)
	data, err := os.ReadFile(filename)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	if len(data) == 0 {
		return 0, nil
	}

	kv, err := DecodeGob(data)
	if err != nil {
		return 0, nil
	}
	return extractReservedKeys(kv), nil
}

// ScanIndexes walks all existing index nodes, calling fn with each IndexKey.
// fn is called outside any lock.
func (p *FileProvider) ScanIndexes(fn func(key index.IndexKey) bool) error {
	indexRoot := p.indexRoot()
	if _, err := os.Stat(indexRoot); os.IsNotExist(err) {
		return nil
	}
	return filepath.Walk(indexRoot, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.IsDir() {
			return nil
		}
		key := index.IndexKey(filepath.Base(path))
		if len(key) == 64 {
			if !fn(key) {
				return filepath.SkipAll
			}
		}
		return nil
	})
}

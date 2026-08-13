// Copyright 2013 Beego Authors
// Copyright 2014 The Macaron Authors
//
// Licensed under the Apache License, Version 2.0 (the "License"): you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS, WITHOUT
// WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the
// License for the specific language governing permissions and limitations
// under the License.

package session

import (
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// FileStore represents a file session store implementation.
type FileStore struct {
	p         *FileProvider
	sid       string
	lock      sync.RWMutex
	data      map[interface{}]interface{}
	createdAt int64 // UnixNano, 0 means not set yet
}

// NewFileStore creates and returns a file session store.
func NewFileStore(p *FileProvider, sid string, kv map[interface{}]interface{}) *FileStore {
	return &FileStore{
		p:    p,
		sid:  sid,
		data: kv,
	}
}

// newFileStoreWithCreatedAt creates a file session store with a known creation time.
func newFileStoreWithCreatedAt(p *FileProvider, sid string, kv map[interface{}]interface{}, createdAt int64) *FileStore {
	return &FileStore{
		p:         p,
		sid:       sid,
		data:      kv,
		createdAt: createdAt,
	}
}

// Set sets value to given key in session.
func (s *FileStore) Set(key, val interface{}) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.data[key] = val
	return nil
}

// Get gets value by given key in session.
func (s *FileStore) Get(key interface{}) interface{} {
	s.lock.RLock()
	defer s.lock.RUnlock()

	return s.data[key]
}

// Delete delete a key from session.
func (s *FileStore) Delete(key interface{}) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	delete(s.data, key)
	return nil
}

// ID returns current session ID.
func (s *FileStore) ID() string {
	return s.sid
}

// Release releases resource and save data to provider.
func (s *FileStore) Release() error {
	s.p.lock.Lock()
	defer s.p.lock.Unlock()

	// Ensure creation time is set (first write wins).
	if s.createdAt == 0 {
		s.createdAt = time.Now().UnixNano()
	}
	s.data[reservedCreateAtKey] = s.createdAt

	data, err := EncodeGob(s.data)

	// Remove reserved key so it stays invisible to callers.
	delete(s.data, reservedCreateAtKey)

	if err != nil {
		return err
	}

	return ioutil.WriteFile(s.p.filepath(s.sid), data, 0o600)
}

// Flush deletes all session data.
func (s *FileStore) Flush() error {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.data = make(map[interface{}]interface{})
	return nil
}

// FileProvider represents a file session provider implementation.
type FileProvider struct {
	lock        sync.RWMutex
	maxlifetime int64
	rootPath    string
}

// Init initializes file session provider with given root path.
func (p *FileProvider) Init(maxlifetime int64, rootPath string) error {
	p.lock.Lock()
	p.maxlifetime = maxlifetime
	p.rootPath = filepath.Clean(rootPath)
	p.lock.Unlock()
	return nil
}

func (p *FileProvider) filepath(sid string) string {
	return filepath.Join(p.rootPath, filepath.Join(string(sid[0]), string(sid[1]), sid))
}

// Read returns raw session store by session ID.
func (p *FileProvider) Read(sid string) (_ RawStore, err error) {
	filename := p.filepath(sid)
	if err = os.MkdirAll(filepath.Dir(filename), 0o700); err != nil {
		return nil, err
	}
	p.lock.RLock()
	defer p.lock.RUnlock()

	var f *os.File
	ok := false
	stat, _ := os.Lstat(filename)
	if stat != nil {
		if !stat.Mode().IsRegular() {
			return nil, fmt.Errorf("session file %s is not a regular file", filename)
		}
		modTime := stat.ModTime().Unix()
		ok = (modTime + p.maxlifetime) >= time.Now().Unix()
	}
	if ok {
		f, err = os.OpenFile(filename, os.O_RDONLY, 0o600)
	} else {
		f, err = os.Create(filename)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if err = os.Chtimes(filename, time.Now(), time.Now()); err != nil {
		return nil, err
	}

	var kv map[interface{}]interface{}
	data, err := ioutil.ReadAll(f)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		kv = make(map[interface{}]interface{})
	} else {
		kv, err = DecodeGob(data)
		if err != nil {
			if err != io.EOF {
				return nil, err
			}
			// the session file has been truncated and is now invalid - therefore all session data is lost
			kv = make(map[interface{}]interface{})
		}
	}
	createdAt := extractReservedKeys(kv)
	return newFileStoreWithCreatedAt(p, sid, kv, createdAt), nil
}

// Exist returns true if session with given ID exists.
func (p *FileProvider) Exist(sid string) (bool, error) {
	p.lock.RLock()
	defer p.lock.RUnlock()
	stat, _ := os.Lstat(p.filepath(sid))
	return stat != nil, nil
}

// Destroy deletes a session by session ID.
func (p *FileProvider) Destroy(sid string) error {
	p.lock.Lock()
	defer p.lock.Unlock()
	return os.Remove(p.filepath(sid))
}

func (p *FileProvider) regenerate(oldsid, sid string) (err error) {
	p.lock.Lock()
	defer p.lock.Unlock()

	filename := p.filepath(sid)
	if stat, _ := os.Lstat(filename); stat != nil {
		return fmt.Errorf("new sid '%s' already exists", sid)
	}

	oldname := p.filepath(oldsid)
	if stat, _ := os.Lstat(oldname); stat == nil {
		data, err := EncodeGob(make(map[interface{}]interface{}))
		if err != nil {
			return err
		}
		if err = os.MkdirAll(filepath.Dir(oldname), 0o700); err != nil {
			return err
		}
		if err = ioutil.WriteFile(oldname, data, 0o600); err != nil {
			return err
		}
	}

	if err = os.MkdirAll(filepath.Dir(filename), 0o700); err != nil {
		return err
	}
	if err = os.Rename(oldname, filename); err != nil {
		return err
	}
	return nil
}

// Regenerate regenerates a session store from old session ID to new one.
func (p *FileProvider) Regenerate(oldsid, sid string) (_ RawStore, err error) {
	if err := p.regenerate(oldsid, sid); err != nil {
		return nil, err
	}

	return p.Read(sid)
}

// Count counts and returns number of sessions.
// Index files under __index__/ are excluded.
func (p *FileProvider) Count() (int, error) {
	count := 0
	indexRoot := p.indexRoot()
	if err := filepath.Walk(p.rootPath, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.IsDir() && path == indexRoot {
			return filepath.SkipDir
		}
		if !fi.IsDir() {
			count++
		}
		return nil
	}); err != nil {
		return 0, fmt.Errorf("error counting session files: %w", err)
	}
	return count, nil
}

// GC calls GC to clean expired sessions.
// Index files under __index__/ are excluded.
func (p *FileProvider) GC() {
	p.lock.RLock()
	defer p.lock.RUnlock()

	if stat, _ := os.Stat(p.rootPath); stat == nil || !stat.IsDir() {
		return
	}

	indexRoot := p.indexRoot()
	if err := filepath.Walk(p.rootPath, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.IsDir() && path == indexRoot {
			return filepath.SkipDir
		}
		if !fi.IsDir() &&
			(fi.ModTime().Unix()+p.maxlifetime) < time.Now().Unix() {
			return os.Remove(path)
		}
		return nil
	}); err != nil {
		log.Printf("error garbage collecting session files: %v", err)
	}
}

func init() {
	Register("file", &FileProvider{})
}

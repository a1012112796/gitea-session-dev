// Copyright 2026 The Gitea Authors. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package index

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"sort"
	"strconv"
)

// IndexKey is the result of normalising + hashing an arbitrary index value.
// It is always 64 hex characters (SHA-256), safe to use directly as a
// filename, memcache key, or any backend key without escaping.
//
// The zero value IndexKey("") means "does not participate in indexing".
type IndexKey string

// IsZero reports whether k is the zero value (no indexing).
func (k IndexKey) IsZero() bool { return k == "" }

// String returns the hex representation (the hash, not the original value).
func (k IndexKey) String() string { return string(k) }

// IndexCanonicalizer allows a custom type to provide its own stable
// canonical representation for hashing. The result is hashed, so it is
// not subject to character-set or length restrictions.
//
// Contract: the same logical index value must always return the same string.
type IndexCanonicalizer interface {
	IndexCanonical() string
}

const maxCanonicalDepth = 10

// canonicalIndexString encodes an arbitrary value into a deterministic string.
// The same logical value produces the same string across processes and time.
//
// REQUIREMENT: the encoding is deliberately not injective across types — it
// carries no type tag, no length prefix and no escaping, so int 7 and string
// "7" both encode to "7", and []string{"a,b"} and []string{"a","b"} both encode
// to "[a,b]". Values that encode alike share an index node.
//
// Callers must therefore use one consistent Go type for the indexer value
// (a uid column, say) on both the write side and the lookup side. Mixing types
// under a single Indexer — storing an int64 uid but looking up the string form
// parsed out of a URL, for instance — lets one value's session list be reached
// through another's. If that guarantee ever has to be enforced here instead,
// tag each branch with its kind; note that doing so invalidates every stored
// index node.
func canonicalIndexString(v interface{}) (string, error) {
	return canonicalIndexStringDepth(reflect.ValueOf(v), 0)
}

func canonicalIndexStringDepth(rv reflect.Value, depth int) (string, error) {
	if depth > maxCanonicalDepth {
		return "", fmt.Errorf("%w: max depth exceeded", ErrInvalidIndexValue)
	}

	// Dereference pointers and interfaces first.
	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface:
		if rv.IsNil() {
			return "<nil>", nil
		}
		return canonicalIndexStringDepth(rv.Elem(), depth+1)
	}

	switch rv.Kind() {
	case reflect.Bool:
		if rv.Bool() {
			return "true", nil
		}
		return "false", nil

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(rv.Int(), 10), nil

	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(rv.Uint(), 10), nil

	case reflect.Float32, reflect.Float64:
		return strconv.FormatFloat(rv.Float(), 'g', -1, 64), nil

	case reflect.String:
		return rv.String(), nil

	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return "<nil>", nil
		}
		var b []byte
		b = append(b, '[')
		for i := 0; i < rv.Len(); i++ {
			if i > 0 {
				b = append(b, ',')
			}
			s, err := canonicalIndexStringDepth(rv.Index(i), depth+1)
			if err != nil {
				return "", err
			}
			b = append(b, s...)
		}
		b = append(b, ']')
		return string(b), nil

	case reflect.Map:
		if rv.IsNil() {
			return "<nil>", nil
		}
		// Encode each entry, then sort by encoded string for determinism.
		type entry struct {
			encKey string
			encVal string
		}
		entries := make([]entry, 0, rv.Len())
		for _, k := range rv.MapKeys() {
			ks, err := canonicalIndexStringDepth(k, depth+1)
			if err != nil {
				return "", err
			}
			vs, err := canonicalIndexStringDepth(rv.MapIndex(k), depth+1)
			if err != nil {
				return "", err
			}
			entries = append(entries, entry{ks, vs})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].encKey < entries[j].encKey })

		var b []byte
		b = append(b, '{')
		for i, e := range entries {
			if i > 0 {
				b = append(b, ',')
			}
			b = append(b, e.encKey...)
			b = append(b, ':')
			b = append(b, e.encVal...)
		}
		b = append(b, '}')
		return string(b), nil

	case reflect.Struct:
		t := rv.Type()
		var b []byte
		b = append(b, t.Name()...)
		b = append(b, '{')
		first := true
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.PkgPath != "" {
				continue // unexported
			}
			fv := rv.Field(i)
			if !fv.CanInterface() {
				continue
			}
			if !first {
				b = append(b, ',')
			}
			first = false
			b = append(b, f.Name...)
			b = append(b, ':')
			s, err := canonicalIndexStringDepth(fv, depth+1)
			if err != nil {
				return "", err
			}
			b = append(b, s...)
		}
		b = append(b, '}')
		return string(b), nil

	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return "", fmt.Errorf("%w: cannot encode %s", ErrInvalidIndexValue, rv.Kind())

	default:
		return "", fmt.Errorf("%w: unsupported kind %s", ErrInvalidIndexValue, rv.Kind())
	}
}

// isIndexZero reports whether v represents the zero / unset value for its type.
// Zero values are treated as "does not participate in indexing", not errors.
//
// This is why an indexer value of 0 or "" can never be indexed: a session that
// has not logged in yet and one whose uid happens to be 0 are indistinguishable
// here. Applications must not use 0 as a real index value.
func isIndexZero(v interface{}) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface:
		if rv.IsNil() {
			return true
		}
		return isIndexZero(rv.Elem().Interface())
	case reflect.Slice, reflect.Map:
		return rv.IsNil() || rv.Len() == 0
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		// Not a zero value — but unencodable; let canonicalIndexString report the error.
		return false
	}
	return rv.IsZero()
}

// hashIndexString is the sole constructor of IndexKey. It uses full SHA-256
// (64 hex chars) without truncation, so a collision would require a preimage
// attack on SHA-256.
func hashIndexString(s string) IndexKey {
	sum := sha256.Sum256([]byte(s))
	return IndexKey(hex.EncodeToString(sum[:]))
}

// IndexKeyOf normalises an arbitrary index value and hashes it into an IndexKey.
// Zero values (nil / 0 / "" / false) and values that cannot be stably encoded
// (func / chan / unsafe.Pointer) return ErrInvalidIndexValue.
//
// Note that the zero check runs before the IndexCanonicalizer branch, so a
// value whose Go representation is zero is rejected even if IndexCanonical()
// would have produced something meaningful. Likewise a canonicalizer declared
// on a pointer receiver is only honoured when the value is passed as a pointer;
// otherwise it falls through to reflection.
func IndexKeyOf(v interface{}) (IndexKey, error) {
	if isIndexZero(v) {
		return "", fmt.Errorf("%w: zero value (%T)", ErrInvalidIndexValue, v)
	}
	if c, ok := v.(IndexCanonicalizer); ok {
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Ptr && rv.IsNil() {
			return "", fmt.Errorf("%w: typed-nil IndexCanonicalizer", ErrInvalidIndexValue)
		}
		return hashIndexString(c.IndexCanonical()), nil
	}
	s, err := canonicalIndexString(v)
	if err != nil {
		return "", err
	}
	return hashIndexString(s), nil
}

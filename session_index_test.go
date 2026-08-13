// Copyright 2026 The Gitea Authors. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package session

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"time"

	chi "github.com/go-chi/chi/v5"
	. "github.com/smartystreets/goconvey/convey"

	"gitea.com/go-chi/session/core"
	"gitea.com/go-chi/session/index"
)

// indexerKey is the session data key the tests index on, the way an
// application would index on "uid". Every index value below is an int64:
// the index encoding carries no type tag, so tests have to be as
// type-consistent as applications do.
const indexerKey = "uid"

// indexTestServer drives an index-enabled router through ordinary HTTP
// requests — cookies and all — so the tests exercise the same path a real
// application takes, and records what the handlers saw.
type indexTestServer struct {
	router *chi.Mux

	// sid of the session that served the most recent request.
	sid string
	// results of the most recent /list and /destroy request.
	listed     []core.RawStoreReadOnly
	listErr    error
	destroyErr error
}

// newIndexTestServer builds a router with session indexing enabled on
// indexerKey. Everything else in opt (provider, MaxIndexSize, Gclifetime …)
// is left as the caller set it.
func newIndexTestServer(opt Options) *indexTestServer {
	opt.IndexerOptions.EnableIndex = true
	opt.IndexerOptions.Indexer = indexerKey

	sessioner, err := Sessioner(opt)
	So(err, ShouldBeNil)

	s := &indexTestServer{router: chi.NewRouter()}
	s.router.Use(sessioner)

	// Plain request: only reports which session served it.
	s.router.Get("/", func(_ http.ResponseWriter, req *http.Request) {
		s.sid = GetSession(req).ID()
	})

	// Login: the index entry is written when the middleware releases the store.
	s.router.Get("/login", func(_ http.ResponseWriter, req *http.Request) {
		sess := GetSession(req)
		So(sess.Set(indexerKey, uidOf(req)), ShouldBeNil)
		s.sid = sess.ID()
	})

	// Logout: drops the indexer value but keeps the session alive.
	s.router.Get("/logout", func(_ http.ResponseWriter, req *http.Request) {
		sess := GetSession(req)
		So(sess.Delete(indexerKey), ShouldBeNil)
		s.sid = sess.ID()
	})

	s.router.Get("/regenerate", func(resp http.ResponseWriter, req *http.Request) {
		sess, err := RegenerateSession(resp, req)
		So(err, ShouldBeNil)
		s.sid = sess.ID()
	})

	s.router.Get("/list", func(_ http.ResponseWriter, req *http.Request) {
		sess := GetSession(req)
		s.sid = sess.ID()
		s.listed, s.listErr = sess.ListStoreByIndexer(uidOf(req))
	})

	// Revoke another device: sid comes from the query, i.e. from the client.
	s.router.Get("/destroy", func(_ http.ResponseWriter, req *http.Request) {
		sess := GetSession(req)
		s.sid = sess.ID()
		s.destroyErr = sess.DestroySessionByID(req.URL.Query().Get("sid"), uidOf(req))
	})

	// GC on demand, so expiry tests do not have to wait for the GC timer.
	s.router.Get("/gc", func(_ http.ResponseWriter, req *http.Request) {
		GetSession(req).GC()
	})

	return s
}

// uidOf reads the ?uid= query parameter as the int64 the tests index on.
func uidOf(req *http.Request) int64 {
	uid, err := strconv.ParseInt(req.URL.Query().Get("uid"), 10, 64)
	So(err, ShouldBeNil)
	return uid
}

// get issues one request replaying cookie ("" starts a fresh session) and
// returns the cookie to use for the next request of the same client.
func (s *indexTestServer) get(path, cookie string) string {
	resp := httptest.NewRecorder()
	req, err := http.NewRequest("GET", path, nil)
	So(err, ShouldBeNil)
	if len(cookie) > 0 {
		req.Header.Set("Cookie", cookie)
	}
	s.router.ServeHTTP(resp, req)

	if set := resp.Header().Get("Set-Cookie"); len(set) > 0 {
		return set
	}
	return cookie
}

// login signs a brand-new session ("device") in as uid.
func (s *indexTestServer) login(uid int64) (cookie, sid string) {
	cookie = s.get("/login?uid="+strconv.FormatInt(uid, 10), "")
	return cookie, s.sid
}

// listSids lists the sessions indexed under uid, as seen through cookie.
func (s *indexTestServer) listSids(uid int64, cookie string) []string {
	s.get("/list?uid="+strconv.FormatInt(uid, 10), cookie)
	So(s.listErr, ShouldBeNil)

	sids := make([]string, 0, len(s.listed))
	for _, store := range s.listed {
		sids = append(sids, store.ID())
	}
	return sids
}

// destroy revokes sid on behalf of uid, from the client holding cookie.
func (s *indexTestServer) destroy(sid string, uid int64, cookie string) error {
	s.get("/destroy?sid="+sid+"&uid="+strconv.FormatInt(uid, 10), cookie)
	return s.destroyErr
}

func testIndexProvider(opt Options) {
	Convey("List sessions by indexer", func() {
		s := newIndexTestServer(opt)

		_, sid1 := s.login(1)
		cookie2, sid2 := s.login(1) // same user, second device
		_, otherSid := s.login(2)
		So(sid1, ShouldNotEqual, sid2)

		sids := s.listSids(1, cookie2)
		So(len(sids), ShouldEqual, 2)
		So(sids, ShouldContain, sid1)
		So(sids, ShouldContain, sid2)
		So(sids, ShouldNotContain, otherSid)

		// The other user still sees exactly their own session.
		So(s.listSids(2, ""), ShouldResemble, []string{otherSid})

		// A value nobody logged in under has no sessions.
		So(len(s.listSids(3, "")), ShouldEqual, 0)
	})

	Convey("Listed sessions are read-only snapshots", func() {
		s := newIndexTestServer(opt)

		cookie, _ := s.login(1)
		s.get("/list?uid=1", cookie)
		So(s.listErr, ShouldBeNil)
		So(len(s.listed), ShouldEqual, 1)

		store := s.listed[0]
		So(store.Get(indexerKey), ShouldEqual, int64(1))

		// Handing out a writable store would let one client write to — or
		// revive — another client's session, so the type must not allow it.
		_, writable := store.(core.RawStore)
		So(writable, ShouldBeFalse)
	})

	Convey("Anonymous sessions are not indexed", func() {
		s := newIndexTestServer(opt)

		cookie := s.get("/", "")
		anonSid := s.sid
		So(anonSid, ShouldNotBeEmpty)

		_, sid := s.login(1)
		sids := s.listSids(1, cookie)
		So(sids, ShouldResemble, []string{sid})
		So(sids, ShouldNotContain, anonSid)

		// A zero index value never participates in indexing.
		s.get("/list?uid=0", cookie)
		So(errors.Is(s.listErr, index.ErrInvalidIndexValue), ShouldBeTrue)
	})

	Convey("Logout unlinks the session from the index", func() {
		s := newIndexTestServer(opt)

		cookie, sid := s.login(1)
		So(s.listSids(1, cookie), ShouldResemble, []string{sid})

		s.get("/logout", cookie)
		So(len(s.listSids(1, cookie)), ShouldEqual, 0)

		// The session itself is untouched — only the index entry is gone.
		s.get("/", cookie)
		So(s.sid, ShouldEqual, sid)
	})

	Convey("Regenerating the session ID moves the index entry", func() {
		s := newIndexTestServer(opt)

		cookie, oldSid := s.login(1)
		cookie = s.get("/regenerate", cookie)
		newSid := s.sid
		So(newSid, ShouldNotEqual, oldSid)

		sids := s.listSids(1, cookie)
		So(sids, ShouldResemble, []string{newSid})
		So(sids, ShouldNotContain, oldSid)
	})

	Convey("DestroySessionByID revokes another device", func() {
		s := newIndexTestServer(opt)

		cookie1, sid1 := s.login(1)
		cookie2, sid2 := s.login(1)

		So(s.destroy(sid1, 1, cookie2), ShouldBeNil)
		So(s.listSids(1, cookie2), ShouldResemble, []string{sid2})

		// The revoked session is really gone: its cookie now yields a new one.
		s.get("/", cookie1)
		So(s.sid, ShouldNotEqual, sid1)
	})

	Convey("DestroySessionByID refuses a session it does not own", func() {
		s := newIndexTestServer(opt)

		cookie1, _ := s.login(1)
		cookie2, sid2 := s.login(2)

		// Knowing a sid is not enough to revoke it.
		err := s.destroy(sid2, 1, cookie1)
		So(errors.Is(err, index.ErrSessionNotOwned), ShouldBeTrue)

		// The victim is still alive and still indexed under its own value.
		So(s.listSids(2, cookie2), ShouldResemble, []string{sid2})
		s.get("/", cookie2)
		So(s.sid, ShouldEqual, sid2)
	})

	Convey("DestroySessionByID is idempotent", func() {
		s := newIndexTestServer(opt)

		cookie, sid := s.login(1)
		So(s.destroy(sid, 1, cookie), ShouldBeNil)
		// Destroying an already destroyed session is a success, not an error.
		So(s.destroy(sid, 1, cookie), ShouldBeNil)
		// So is destroying a well-formed sid that never existed.
		So(s.destroy("0123456789abcdef", 1, cookie), ShouldBeNil)
	})

	Convey("DestroySessionByID rejects an invalid sid", func() {
		s := newIndexTestServer(opt)

		cookie, _ := s.login(1)
		err := s.destroy("../session/ad2c7e3cbecfcf486", 1, cookie)
		So(err, ShouldNotBeNil)
		So(err.Error(), ShouldContainSubstring, "invalid 'sid': ")
	})

	Convey("MaxIndexSize evicts the oldest session", func() {
		opt2 := opt
		opt2.IndexerOptions.MaxIndexSize = 2
		s := newIndexTestServer(opt2)

		cookie1, sid1 := s.login(1)
		_, sid2 := s.login(1)
		cookie3, sid3 := s.login(1)

		sids := s.listSids(1, cookie3)
		So(len(sids), ShouldEqual, 2)
		So(sids, ShouldContain, sid2)
		So(sids, ShouldContain, sid3)
		So(sids, ShouldNotContain, sid1)

		// Eviction destroys the session, so it doubles as a concurrent
		// session limit rather than just trimming the index.
		s.get("/", cookie1)
		So(s.sid, ShouldNotEqual, sid1)
	})

	Convey("Expired sessions leave the index", func() {
		opt2 := opt
		opt2.Gclifetime = 1
		s := newIndexTestServer(opt2)

		cookie, sid := s.login(1)
		So(s.listSids(1, cookie), ShouldResemble, []string{sid})

		time.Sleep(2 * time.Second)
		s.get("/gc", "")

		So(len(s.listSids(1, "")), ShouldEqual, 0)
	})

	Convey("Index operations require the index to be enabled", func() {
		c := chi.NewRouter()
		sessioner, err := Sessioner(opt)
		So(err, ShouldBeNil)
		c.Use(sessioner)
		c.Get("/", func(_ http.ResponseWriter, req *http.Request) {
			sess := GetSession(req)

			stores, err := sess.ListStoreByIndexer(int64(1))
			So(stores, ShouldBeNil)
			So(err, ShouldNotBeNil)

			So(sess.DestroySessionByID(sess.ID(), int64(1)), ShouldNotBeNil)
		})

		resp := httptest.NewRecorder()
		req, err := http.NewRequest("GET", "/", nil)
		So(err, ShouldBeNil)
		c.ServeHTTP(resp, req)
	})
}

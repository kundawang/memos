// Package fakewebdav provides an in-process WebDAV service for tests. It
// implements just enough of RFC 4918 (PUT, GET, DELETE, MKCOL, MOVE and the
// response status codes the driver relies on) over an in-memory tree, and
// records every request so tests can assert paths, headers and failures.
package fakewebdav

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
)

// entry is one node of the in-memory WebDAV tree. Directories keep content
// nil; files hold their bytes and content type.
type entry struct {
	dir         bool
	content     []byte
	contentType string
}

// Server is an in-memory WebDAV HTTP service.
type Server struct {
	URL string

	mu   sync.Mutex
	tree map[string]*entry
	// FailNext makes the next request of the named method fail once with
	// FailNextStatus, so a test can inject a mid-operation failure.
	failNext       map[string]int
	requestLog     []RecordedRequest
	authUser       string
	authPass       string
	requireAuth    bool
	redirectTarget string
	httpServer     *httptest.Server
}

// RecordedRequest captures what the fake received.
type RecordedRequest struct {
	Method string
	Path   string
	Header http.Header
}

// New starts an in-process WebDAV service rooted at /.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{
		tree:     map[string]*entry{"/": {dir: true}},
		failNext: map[string]int{},
	}
	s.httpServer = httptest.NewServer(s.handler())
	t.Cleanup(s.httpServer.Close)
	s.URL = s.httpServer.URL
	return s
}

// RequireBasicAuth makes the server demand the given credentials.
func (s *Server) RequireBasicAuth(username, password string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requireAuth = true
	s.authUser, s.authPass = username, password
}

// FailNext arranges the next request of method to answer with status once.
func (s *Server) FailNext(method string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failNext[method] = status
}

// RedirectNext makes the next request of method answer a 307 to target once.
func (s *Server) RedirectNext(method, target string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.redirectTarget = ""
	s.failNext[method] = -307
	s.redirectTarget = target
}

// Requests returns a copy of the request log.
func (s *Server) Requests() []RecordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]RecordedRequest, len(s.requestLog))
	copy(out, s.requestLog)
	return out
}

// Object returns the bytes stored at objectPath, or false when absent.
func (s *Server) Object(objectPath string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.tree[path.Clean("/"+objectPath)]
	if !ok || item.dir {
		return nil, false
	}
	return append([]byte(nil), item.content...), true
}

// Exists reports whether a node (file or collection) is present.
func (s *Server) Exists(objectPath string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.tree[path.Clean("/"+objectPath)]
	return ok
}

func (s *Server) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requestLog = append(s.requestLog, RecordedRequest{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone()})
		if s.requireAuth {
			user, pass, ok := r.BasicAuth()
			if !ok || user != s.authUser || pass != s.authPass {
				s.mu.Unlock()
				w.Header().Set("WWW-Authenticate", `Basic realm="fakewebdav"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		if status, ok := s.failNext[r.Method]; ok {
			delete(s.failNext, r.Method)
			target := s.redirectTarget
			s.redirectTarget = ""
			s.mu.Unlock()
			if status == -307 {
				http.Redirect(w, r, target, http.StatusTemporaryRedirect)
				return
			}
			w.WriteHeader(status)
			return
		}
		s.mu.Unlock()

		switch r.Method {
		case http.MethodGet:
			s.handleGet(w, r)
		case http.MethodPut:
			s.handlePut(w, r)
		case http.MethodDelete:
			s.handleDelete(w, r)
		case "MKCOL":
			s.handleMKCOL(w, r)
		case "MOVE":
			s.handleMove(w, r)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
}

func cleanRequestPath(raw string) string {
	return path.Clean("/" + strings.TrimPrefix(raw, "/"))
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	objectPath := cleanRequestPath(r.URL.Path)
	s.mu.Lock()
	item, ok := s.tree[objectPath]
	s.mu.Unlock()
	if !ok || item.dir {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Header.Get("Range") != "" {
		start, end, ok2 := parseRange(r.Header.Get("Range"), int64(len(item.content)))
		if !ok2 {
			w.Header().Set("Content-Range", "bytes */"+itoa(len(item.content)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		part := item.content[start : end+1]
		w.Header().Set("Content-Range", "bytes "+itoa64(start)+"-"+itoa64(end)+"/"+itoa(len(item.content)))
		w.Header().Set("Content-Length", itoa(len(part)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(part)
		return
	}
	w.Header().Set("Content-Length", itoa(len(item.content)))
	if item.contentType != "" {
		w.Header().Set("Content-Type", item.contentType)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, bytes.NewReader(item.content))
}

func (s *Server) handlePut(w http.ResponseWriter, r *http.Request) {
	objectPath := cleanRequestPath(r.URL.Path)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Every parent collection must exist, like a real WebDAV server.
	parent := path.Dir(objectPath)
	if _, ok := s.tree[parent]; !ok {
		w.WriteHeader(http.StatusConflict)
		return
	}
	_, existed := s.tree[objectPath]
	s.tree[objectPath] = &entry{content: body, contentType: r.Header.Get("Content-Type")}
	if existed {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	objectPath := cleanRequestPath(r.URL.Path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.tree[objectPath]; !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	prefix := objectPath + "/"
	for nodePath := range s.tree {
		if nodePath == objectPath || strings.HasPrefix(nodePath, prefix) {
			delete(s.tree, nodePath)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMKCOL(w http.ResponseWriter, r *http.Request) {
	objectPath := cleanRequestPath(r.URL.Path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.tree[objectPath]; ok {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	parent := path.Dir(objectPath)
	if _, ok := s.tree[parent]; !ok {
		w.WriteHeader(http.StatusConflict)
		return
	}
	s.tree[objectPath] = &entry{dir: true}
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) handleMove(w http.ResponseWriter, r *http.Request) {
	destination := r.Header.Get("Destination")
	if destination == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// Destination is absolute; compare its path component.
	destURL, err := parseDestination(destination)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	from := cleanRequestPath(r.URL.Path)
	to := cleanRequestPath(destURL.Path)
	s.mu.Lock()
	defer s.mu.Unlock()
	source, ok := s.tree[from]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if _, exists := s.tree[to]; exists {
		if r.Header.Get("Overwrite") == "F" {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
	}
	if _, ok := s.tree[path.Dir(to)]; !ok {
		w.WriteHeader(http.StatusConflict)
		return
	}
	s.tree[to] = source
	delete(s.tree, from)
	w.WriteHeader(http.StatusCreated)
}

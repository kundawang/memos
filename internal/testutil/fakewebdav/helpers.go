package fakewebdav

import (
	"net/url"
	"slices"
	"strconv"
	"strings"

	storepb "github.com/usememos/memos/proto/gen/store"
)

func itoa(value int) string {
	return strconv.Itoa(value)
}

func itoa64(value int64) string {
	return strconv.FormatInt(value, 10)
}

// parseRange handles a single "bytes=start-end" or "bytes=start-" range.
func parseRange(headerValue string, size int64) (int64, int64, bool) {
	if !strings.HasPrefix(headerValue, "bytes=") || strings.Contains(headerValue, ",") {
		return 0, 0, false
	}
	part := strings.TrimPrefix(headerValue, "bytes=")
	bounds := strings.SplitN(part, "-", 2)
	if len(bounds) != 2 || bounds[0] == "" {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(bounds[0], 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if bounds[1] != "" {
		parsedEnd, err := strconv.ParseInt(bounds[1], 10, 64)
		if err != nil || parsedEnd < start {
			return 0, 0, false
		}
		end = min(parsedEnd, size-1)
	}
	return start, end, true
}

func parseDestination(raw string) (*url.URL, error) {
	return url.Parse(raw)
}

// Config builds a WebDAV storage configuration targeting the fake service.
func (s *Server) Config(rootPath string) *storepb.StorageWebDAVConfig {
	return &storepb.StorageWebDAVConfig{
		Endpoint: s.URL,
		RootPath: rootPath,
		Username: "memos",
		Password: "secret",
	}
}

// CountRequests returns how many requests of method the fake received.
func (s *Server) CountRequests(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, recorded := range s.requestLog {
		if recorded.Method == method {
			count++
		}
	}
	return count
}

// LastRequest returns the most recent request of method and whether one exists.
func (s *Server) LastRequest(method string) (RecordedRequest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range slices.Backward(s.requestLog) {
		if v.Method == method {
			return v, true
		}
	}
	return RecordedRequest{}, false
}

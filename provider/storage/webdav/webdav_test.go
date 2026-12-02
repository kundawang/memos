package webdav

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/usememos/memos/internal/testutil/fakewebdav"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/provider/storage/objectio"
)

func newTestDriver(t *testing.T, config *storepb.StorageWebDAVConfig) *Driver {
	t.Helper()
	driver, err := NewDriver(context.Background(), config)
	require.NoError(t, err)
	return driver
}

func TestDriverObjectLifecycle(t *testing.T) {
	ctx := context.Background()
	fake := fakewebdav.New(t)
	driver := newTestDriver(t, fake.Config("memos/attachments"))

	content := []byte("attachment stored over WebDAV")
	key, err := driver.UploadObject(ctx, "assets/notes/test.txt", "text/plain", bytes.NewReader(content))
	require.NoError(t, err)
	require.Equal(t, "assets/notes/test.txt", key)

	// The final object sits under the configured root; only it remains, the
	// staging temp object is gone after the MOVE.
	stored, ok := fake.Object("/memos/attachments/assets/notes/test.txt")
	require.True(t, ok)
	require.Equal(t, content, stored)
	var moveSeen bool
	for _, recorded := range fake.Requests() {
		if recorded.Method != "MOVE" {
			continue
		}
		moveSeen = true
		require.Equal(t, fake.URL+"/memos/attachments/assets/notes/test.txt", recorded.Header.Get("Destination"))
		require.Equal(t, "F", recorded.Header.Get("Overwrite"))
	}
	require.True(t, moveSeen)

	downloaded, err := driver.GetObject(ctx, key)
	require.NoError(t, err)
	require.Equal(t, content, downloaded)

	stream, err := driver.GetObjectStream(ctx, key, "")
	require.NoError(t, err)
	require.Equal(t, int64(len(content)), stream.ContentLength)
	streamed, err := io.ReadAll(stream.Body)
	require.NoError(t, err)
	require.NoError(t, stream.Body.Close())
	require.Equal(t, content, streamed)

	partial, err := driver.GetObjectStream(ctx, key, "bytes=4-9")
	require.NoError(t, err)
	partialContent, err := io.ReadAll(partial.Body)
	require.NoError(t, err)
	require.NoError(t, partial.Body.Close())
	require.Equal(t, content[4:10], partialContent)
	require.Equal(t, "bytes 4-9/29", partial.ContentRange)

	// Delete is idempotent: a second delete of the gone object converges.
	require.NoError(t, driver.DeleteObject(ctx, key))
	require.NoError(t, driver.DeleteObject(ctx, key))
	_, ok = fake.Object("/memos/attachments/assets/notes/test.txt")
	require.False(t, ok)
}

func TestDriverCreatesParentCollections(t *testing.T) {
	ctx := context.Background()
	fake := fakewebdav.New(t)
	driver := newTestDriver(t, fake.Config("root"))

	_, err := driver.UploadObject(ctx, "a/b/c/deep.txt", "text/plain", strings.NewReader("deep"))
	require.NoError(t, err)
	stored, ok := fake.Object("/root/a/b/c/deep.txt")
	require.True(t, ok)
	require.Equal(t, "deep", string(stored))
}

func TestDriverRejectsPathTraversal(t *testing.T) {
	ctx := context.Background()
	fake := fakewebdav.New(t)
	driver := newTestDriver(t, fake.Config("root"))

	for _, key := range []string{
		"/etc/passwd",
		"../escape.txt",
		"assets/../../escape.txt",
		"assets/./../escape.txt",
		`assets\..\escape.txt`,
	} {
		_, err := driver.UploadObject(ctx, key, "text/plain", strings.NewReader("x"))
		require.Error(t, err, key)
		_, err = driver.GetObject(ctx, key)
		require.Error(t, err, key)
	}
}

func TestDriverRejectsBadEndpointAndRoot(t *testing.T) {
	for _, config := range []*storepb.StorageWebDAVConfig{
		{Endpoint: "", RootPath: "root"},
		{Endpoint: "not a url", RootPath: "root"},
		{Endpoint: "ftp://dav.example.com", RootPath: "root"},
		{Endpoint: "https://dav.example.com?query=1", RootPath: "root"},
		{Endpoint: "https://dav.example.com#fragment", RootPath: "root"},
	} {
		_, err := NewDriver(context.Background(), config)
		require.Error(t, err)
	}
}

func TestDriverRootContainment(t *testing.T) {
	ctx := context.Background()
	fake := fakewebdav.New(t)
	// A root with traversal-looking input is normalized to a safe collection.
	driver := newTestDriver(t, &storepb.StorageWebDAVConfig{
		Endpoint: fake.URL, RootPath: "/memos/../memos/attachments/",
	})
	_, err := driver.UploadObject(ctx, "a.txt", "text/plain", strings.NewReader("ok"))
	require.NoError(t, err)
	_, ok := fake.Object("/memos/attachments/a.txt")
	require.True(t, ok)
}

func TestDriverBasicAuth(t *testing.T) {
	ctx := context.Background()
	fake := fakewebdav.New(t)
	fake.RequireBasicAuth("memos", "secret")
	config := fake.Config("root")

	authenticated := newTestDriver(t, config)
	_, err := authenticated.GetObject(ctx, "missing.txt")
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")

	wrong := newTestDriver(t, &storepb.StorageWebDAVConfig{
		Endpoint: fake.URL, RootPath: "root", Username: "memos", Password: "wrong",
	})
	_, err = wrong.GetObject(ctx, "missing.txt")
	require.Error(t, err)
	require.Contains(t, err.Error(), "401")

	anonymous := newTestDriver(t, &storepb.StorageWebDAVConfig{Endpoint: fake.URL, RootPath: "root"})
	_, err = anonymous.GetObject(ctx, "missing.txt")
	require.Error(t, err)
	require.Contains(t, err.Error(), "401")
}

func TestDriverRetriesRetryableFailures(t *testing.T) {
	ctx := context.Background()
	fake := fakewebdav.New(t)
	driver := newTestDriver(t, fake.Config("root"))

	t.Run("connection failure is retryable", func(t *testing.T) {
		closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closedURL := closed.URL
		closed.Close()
		failing := newTestDriver(t, &storepb.StorageWebDAVConfig{Endpoint: closedURL, RootPath: "root"})
		_, err := failing.GetObject(ctx, "a.txt")
		require.Error(t, err)
		require.ErrorIs(t, err, ErrRetryable)
		err = failing.DeleteObject(ctx, "a.txt")
		require.ErrorIs(t, err, ErrRetryable)
	})

	t.Run("5xx is retryable", func(t *testing.T) {
		fake.FailNext(http.MethodGet, http.StatusBadGateway)
		_, err := driver.GetObject(ctx, "a.txt")
		require.Error(t, err)
		require.ErrorIs(t, err, ErrRetryable)
		fake.FailNext(http.MethodDelete, http.StatusServiceUnavailable)
		require.ErrorIs(t, driver.DeleteObject(ctx, "a.txt"), ErrRetryable)
	})

	t.Run("retry after staging failure reuses and overwrites the temp object", func(t *testing.T) {
		// First attempt: the staged PUT fails with a 503 before any object
		// exists. A retry succeeds and leaves exactly one final object.
		fake.FailNext(http.MethodPut, http.StatusServiceUnavailable)
		_, err := driver.UploadObject(ctx, "retry.txt", "text/plain", strings.NewReader("first"))
		require.Error(t, err)
		require.ErrorIs(t, err, ErrRetryable)

		key, err := driver.UploadObject(ctx, "retry.txt", "text/plain", strings.NewReader("second"))
		require.NoError(t, err)
		stored, ok := fake.Object("/root/retry.txt")
		require.True(t, ok)
		require.Equal(t, "second", string(stored))
		require.NoError(t, driver.DeleteObject(ctx, key))
	})
}

func TestDriverInterruptedUploadLeavesNoFinalObject(t *testing.T) {
	ctx := context.Background()
	fake := fakewebdav.New(t)
	driver := newTestDriver(t, fake.Config("root"))

	pr, pw := io.Pipe()
	uploadErr := make(chan error, 1)
	go func() {
		_, err := driver.UploadObject(ctx, "interrupted.bin", "application/octet-stream", pr)
		uploadErr <- err
	}()
	// Write some bytes, then break the stream before it finishes.
	go func() {
		_, _ = pw.Write([]byte("partial-bytes"))
		_ = pw.CloseWithError(errors.New("connection reset by peer"))
	}()
	err := <-uploadErr
	require.Error(t, err)
	require.ErrorIs(t, err, ErrRetryable)

	// No final object may appear after a failed upload.
	_, ok := fake.Object("/root/interrupted.bin")
	require.False(t, ok)
	// A retry with complete content commits normally.
	_, err = driver.UploadObject(ctx, "interrupted.bin", "application/octet-stream", strings.NewReader("complete-bytes"))
	require.NoError(t, err)
	stored, ok := fake.Object("/root/interrupted.bin")
	require.True(t, ok)
	require.Equal(t, "complete-bytes", string(stored))
}

func TestDriverMoveFailureLeavesTempForRetry(t *testing.T) {
	ctx := context.Background()
	fake := fakewebdav.New(t)
	driver := newTestDriver(t, fake.Config("root"))

	// The staged PUT succeeds; the finalizing MOVE fails. The final key stays
	// absent and the failure is retryable.
	fake.FailNext("MOVE", http.StatusBadGateway)
	_, err := driver.UploadObject(ctx, "move-fail.txt", "text/plain", strings.NewReader("content"))
	require.Error(t, err)
	require.ErrorIs(t, err, ErrRetryable)
	_, ok := fake.Object("/root/move-fail.txt")
	require.False(t, ok)

	// Retry overwrites the leftover temp object and completes the MOVE.
	_, err = driver.UploadObject(ctx, "move-fail.txt", "text/plain", strings.NewReader("content"))
	require.NoError(t, err)
	stored, ok := fake.Object("/root/move-fail.txt")
	require.True(t, ok)
	require.Equal(t, "content", string(stored))
}

func TestDriverRedirectStaysOnEndpoint(t *testing.T) {
	ctx := context.Background()
	fake := fakewebdav.New(t)
	driver := newTestDriver(t, fake.Config("root"))

	t.Run("same-origin redirect inside the root is followed once", func(t *testing.T) {
		fake.RedirectNext(http.MethodGet, fake.URL+"/root/relocated.txt")
		// Seed the relocation target.
		_, err := driver.UploadObject(ctx, "relocated.txt", "text/plain", strings.NewReader("moved"))
		require.NoError(t, err)
		_, err = driver.GetObject(ctx, "relocated.txt")
		require.NoError(t, err)
	})

	t.Run("same-origin redirect outside the root is refused", func(t *testing.T) {
		fake.RedirectNext(http.MethodGet, fake.URL+"/elsewhere/secret.txt")
		_, err := driver.GetObject(ctx, "relocated.txt")
		require.Error(t, err)
		require.Contains(t, err.Error(), "leaves the configured root")
	})

	t.Run("off-origin redirect is refused with credentials intact", func(t *testing.T) {
		evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// If the client followed here, it would have sent basic auth.
			if user, _, ok := r.BasicAuth(); ok {
				t.Errorf("credentials leaked to redirect target as %q", user)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer evil.Close()
		fake.RedirectNext(http.MethodGet, evil.URL+"/stolen")
		_, err := driver.GetObject(ctx, "relocated.txt")
		require.Error(t, err)
		require.Contains(t, err.Error(), "leaves the configured endpoint")
	})
}

func TestDriverRangeNotSatisfiable(t *testing.T) {
	ctx := context.Background()
	fake := fakewebdav.New(t)
	driver := newTestDriver(t, fake.Config("root"))
	_, err := driver.UploadObject(ctx, "small.txt", "text/plain", strings.NewReader("abc"))
	require.NoError(t, err)

	_, err = driver.GetObjectStream(ctx, "small.txt", "bytes=100-200")
	require.ErrorIs(t, err, objectio.ErrRangeNotSatisfiable)
	var rangeErr *objectio.RangeNotSatisfiableError
	require.ErrorAs(t, err, &rangeErr)
	require.Equal(t, "bytes */3", rangeErr.ContentRange)
}

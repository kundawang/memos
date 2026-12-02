package fileserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/usememos/memos/internal/httphandler"
	"github.com/usememos/memos/internal/memopdf"
	"github.com/usememos/memos/internal/ratelimit"
	apipb "github.com/usememos/memos/proto/gen/api"
	"github.com/usememos/memos/server/auth"
	"github.com/usememos/memos/store"
)

type memoPDFExportFixture struct {
	fs     *FileServerService
	stores *store.Store
	mux    *http.ServeMux
	user   *store.User
	secret string
}

func newMemoPDFExportFixture(ctx context.Context, t *testing.T) (*memoPDFExportFixture, func()) {
	t.Helper()
	svc, fs, stores, cleanup := newShareAttachmentTestServices(ctx, t)
	fs.MemoPDFExporter = svc
	fs.RateLimiter = ratelimit.NewMemoryLimiter(ratelimit.DefaultPolicy())

	user, err := stores.CreateUser(ctx, &store.User{Username: "pdf-reviewer", Role: store.RoleUser, Email: "pdf-reviewer@example.com"})
	require.NoError(t, err)
	userCtx := context.WithValue(ctx, auth.UserIDContextKey, user.ID)
	_, err = svc.CreateMemo(userCtx, &apipb.CreateMemoRequest{Memo: &apipb.Memo{
		Content:    "离线审阅内容 #review",
		Visibility: apipb.Visibility_PRIVATE,
	}})
	require.NoError(t, err)

	mux := http.NewServeMux()
	fs.RegisterRoutes(mux, http.HandlerFunc(httphandler.NotFound))
	return &memoPDFExportFixture{fs: fs, stores: stores, mux: mux, user: user, secret: svc.Secret}, cleanup
}

func (f *memoPDFExportFixture) request(t *testing.T, method, target string, as *store.User) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	if as != nil {
		req.AddCookie(newRefreshTokenCookie(context.Background(), t, f.stores, as.ID, f.secret))
	}
	recorder := httptest.NewRecorder()
	f.mux.ServeHTTP(recorder, req)
	return recorder
}

func TestServeMemoPDFExport_StreamsFilteredPDF(t *testing.T) {
	ctx := context.Background()
	f, cleanup := newMemoPDFExportFixture(ctx, t)
	defer cleanup()

	recorder := f.request(t, http.MethodGet, "/file/me/memos/export.pdf?tag=review", f.user)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "application/pdf", recorder.Header().Get("Content-Type"))
	require.Regexp(t, `^attachment; filename=memos-review-pdf-reviewer-\d{8}T\d{6}Z\.pdf$`, recorder.Header().Get("Content-Disposition"))
	require.Equal(t, privateAttachmentCacheControl, recorder.Header().Get("Cache-Control"))
	require.True(t, len(recorder.Body.Bytes()) > 0)
	require.Equal(t, "%PDF-1.4", recorder.Body.String()[:len("%PDF-1.4")])

	pages := memopdf.ExtractTextForTest(recorder.Body.Bytes())
	require.Contains(t, joinPages(pages), "离线审阅内容")
}

func TestServeMemoPDFExport_AnonymousRejected(t *testing.T) {
	ctx := context.Background()
	f, cleanup := newMemoPDFExportFixture(ctx, t)
	defer cleanup()

	require.Equal(t, http.StatusUnauthorized, f.request(t, http.MethodGet, "/file/me/memos/export.pdf", nil).Code)
}

func TestServeMemoPDFExport_IllegalDateIs400(t *testing.T) {
	ctx := context.Background()
	f, cleanup := newMemoPDFExportFixture(ctx, t)
	defer cleanup()

	recorder := f.request(t, http.MethodGet, "/file/me/memos/export.pdf?from=not-a-date", f.user)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
	require.Contains(t, recorder.Body.String(), "invalid from date")
}

func TestServeMemoPDFExport_IllegalFilterIs400(t *testing.T) {
	ctx := context.Background()
	f, cleanup := newMemoPDFExportFixture(ctx, t)
	defer cleanup()

	recorder := f.request(t, http.MethodGet, "/file/me/memos/export.pdf?filter=not_valid_cel(", f.user)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Contains(t, recorder.Body.String(), "invalid export filter")
}

func TestServeMemoPDFExport_HeadPreflightWritesNothing(t *testing.T) {
	ctx := context.Background()
	f, cleanup := newMemoPDFExportFixture(ctx, t)
	defer cleanup()

	head := f.request(t, http.MethodHead, "/file/me/memos/export.pdf", f.user)
	require.Equal(t, http.StatusOK, head.Code)
	require.Equal(t, "application/pdf", head.Header().Get("Content-Type"))
	require.Zero(t, head.Body.Len())
}

func TestServeMemoPDFExport_RateLimited(t *testing.T) {
	ctx := context.Background()
	f, cleanup := newMemoPDFExportFixture(ctx, t)
	defer cleanup()

	budget := ratelimit.DefaultPolicy()[ratelimit.ScopeArchiveUser].Limit
	for range budget {
		require.Equal(t, http.StatusOK, f.request(t, http.MethodGet, "/file/me/memos/export.pdf", f.user).Code)
	}
	exhausted := f.request(t, http.MethodGet, "/file/me/memos/export.pdf", f.user)
	require.Equal(t, http.StatusTooManyRequests, exhausted.Code)
	require.NotEmpty(t, exhausted.Header().Get("Retry-After"))
}

func TestServeMemoPDFExport_RouteDisabledWithoutExporter(t *testing.T) {
	ctx := context.Background()
	f, cleanup := newMemoPDFExportFixture(ctx, t)
	defer cleanup()
	f.fs.MemoPDFExporter = nil
	require.Equal(t, http.StatusNotFound, f.request(t, http.MethodGet, "/file/me/memos/export.pdf", f.user).Code)
}

func joinPages(pages []string) string {
	result := ""
	for _, page := range pages {
		result += page + "\n"
	}
	return result
}

package fileserver

import (
	"context"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/usememos/memos/core/memoexport"
	"github.com/usememos/memos/core/memopdfexport"
	"github.com/usememos/memos/internal/httphandler"
	"github.com/usememos/memos/internal/ratelimit"
	"github.com/usememos/memos/server/auth"
	"github.com/usememos/memos/store"
)

// memoPDFExportRoute lets a signed-in user download a PDF of the memos they
// can currently read, narrowed by tag, time range, and CEL filter.
const memoPDFExportRoute = "/file/me/memos/export.pdf"

// pdfMediaType is the registered PDF media type used for the download.
const pdfMediaType = "application/pdf"

// pdfExportMaxConcurrent bounds how many review documents render at once.
const pdfExportMaxConcurrent = 2

// MemoPDFExporter writes the caller's filtered memo review document. The API
// service implements it; the file server owns the HTTP side so rendering stays
// behind the same auth, rate limit, and semaphore machinery as the archive.
type MemoPDFExporter interface {
	WriteFilteredMemoPDF(ctx context.Context, request *memopdfexport.Request, w io.Writer, exportTime time.Time) (*memopdfexport.Result, error)
}

// serveMemoPDFExport streams a filtered PDF review document to its caller.
// Anonymous callers are refused. Query parsing errors answer 400 before any
// work runs. As with the archive, HEAD answers every check with headers alone
// and only one render per semaphore slot runs at a time.
func (s *FileServerService) serveMemoPDFExport(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	if s.MemoPDFExporter == nil {
		return &httphandler.Error{Code: http.StatusNotFound, Message: http.StatusText(http.StatusNotFound)}
	}
	setSecurityHeaders(w)
	w.Header().Set("Cache-Control", privateAttachmentCacheControl)

	caller, err := s.getCurrentUser(ctx, r)
	if err != nil {
		return &httphandler.Error{Code: http.StatusInternalServerError, Message: "failed to get current user", Cause: err}
	}
	if caller == nil {
		return &httphandler.Error{Code: http.StatusUnauthorized, Message: "unauthorized access"}
	}
	// The API service resolves the caller from the request context, so carry
	// the file server's authenticated identity into the export call.
	ctx = context.WithValue(ctx, auth.UserIDContextKey, caller.ID)

	query := r.URL.Query()
	request, err := memopdfexport.ParseRequest(
		query.Get("tag"),
		query.Get("from"),
		query.Get("to"),
		query.Get("filter"),
	)
	if err != nil {
		return &httphandler.Error{Code: http.StatusBadRequest, Message: err.Error()}
	}

	preflight := r.Method == http.MethodHead
	if err := s.admitPDFExport(w, caller, preflight); err != nil {
		return err
	}
	if !preflight {
		defer s.memoPDFExportSemaphore.Release(1)
	}

	exportTime := time.Now().UTC().Truncate(time.Second)
	w.Header().Set("Content-Type", pdfMediaType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
		"filename": memoPDFFilename(caller.Username, exportTime),
	}))
	if preflight {
		w.WriteHeader(http.StatusOK)
		return nil
	}

	body := &commitOnWrite{ResponseWriter: w}
	result, err := s.MemoPDFExporter.WriteFilteredMemoPDF(ctx, request, body, exportTime)
	if err != nil {
		if body.committed && ctx.Err() == nil {
			slog.Error("memo PDF export failed", slog.Int("caller", int(caller.ID)), slog.Any("error", err))
		}
		code, message := pdfExportError(err)
		return &httphandler.Error{Code: code, Message: message, Cause: err}
	}
	if result != nil && result.Truncated {
		slog.Warn("memo PDF export reached the memo bound", slog.Int("caller", int(caller.ID)), slog.Int("limit", memopdfexport.MaxExportMemos))
	}
	return nil
}

// admitPDFExport charges the caller's archive budget and takes a PDF render
// slot. A preflight only looks and consumes nothing.
func (s *FileServerService) admitPDFExport(w http.ResponseWriter, caller *store.User, preflight bool) error {
	key := strconv.Itoa(int(caller.ID))
	if s.RateLimiter != nil {
		var decision ratelimit.Decision
		if preflight {
			decision = s.RateLimiter.Allowed(ratelimit.ScopeArchiveUser, key, 1)
		} else {
			decision = s.RateLimiter.Consume(ratelimit.ScopeArchiveUser, key, 1)
		}
		if !decision.Allowed {
			w.Header().Set("Retry-After", strconv.Itoa(max(int(decision.RetryAfter.Seconds()), 1)))
			return &httphandler.Error{Code: http.StatusTooManyRequests, Message: "too many exports, try again later"}
		}
	}
	if !s.memoPDFExportSemaphore.TryAcquire(1) {
		if s.RateLimiter != nil && !preflight {
			s.RateLimiter.Refund(ratelimit.ScopeArchiveUser, key, 1)
		}
		return &httphandler.Error{Code: http.StatusTooManyRequests, Message: "another export is running, try again later"}
	}
	if preflight {
		s.memoPDFExportSemaphore.Release(1)
	}
	return nil
}

// memoPDFFilename is memos-review-<username>-<YYYYMMDDTHHMMSSZ>.pdf.
func memoPDFFilename(username string, exportTime time.Time) string {
	return "memos-review-" + memoexport.SafeFilename(username) + "-" + exportTime.UTC().Format("20060102T150405Z") + ".pdf"
}

// pdfExportError maps the API service's gRPC-style failures onto HTTP status
// codes. A malformed filter is the caller's fault (400); everything else is a
// server-side failure and stays 500.
func pdfExportError(err error) (int, string) {
	if status.Code(err) == codes.InvalidArgument {
		return http.StatusBadRequest, "invalid export filter"
	}
	return http.StatusInternalServerError, "failed to export memos as PDF"
}

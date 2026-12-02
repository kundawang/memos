package api

import (
	"context"
	"io"
	"time"

	"github.com/pkg/errors"

	"github.com/usememos/memos/core/memopdfexport"
)

// WriteFilteredMemoPDF renders the memos the caller can currently read, narrowed
// by request, into a PDF review document on w. The read scope is the same
// predicate ListMemos uses, so a memo placed in a Space whose membership the
// caller lost disappears from the document without any extra check. Every row
// is loaded and rendered before w receives a byte; a failure leaves w empty.
func (s *APIService) WriteFilteredMemoPDF(ctx context.Context, request *memopdfexport.Request, w io.Writer, exportTime time.Time) (*memopdfexport.Result, error) {
	accessScope, currentUser, err := s.resolveMemoAccessScope(ctx)
	if err != nil {
		return nil, err
	}
	if currentUser == nil {
		return nil, errors.New("user not authenticated")
	}
	// Compile, render, and authorize the CEL filter exactly as ListMemos does,
	// so a syntax error is InvalidArgument and a named Space cannot be probed
	// without membership.
	if request.Filter != "" {
		if err := s.validateMemoFilterForUser(ctx, request.Filter, currentUser); err != nil {
			return nil, err
		}
	}

	exporter := memopdfexport.NewExporter(s.Store, s.Profile.InstanceURL)
	return exporter.Write(ctx, request, accessScope, w, exportTime)
}

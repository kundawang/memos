package memopdfexport

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pkg/errors"

	"github.com/usememos/memos/core/memoexport"
	"github.com/usememos/memos/internal/memopdf"
	"github.com/usememos/memos/store"
)

// truncationMarker ends a memo whose content exceeded MaxContentBytes.
const truncationMarker = "\n…[truncated]"

// Result reports what one export contained.
type Result struct {
	// MemoCount is the number of memos written to the document.
	MemoCount int
	// Truncated is true when the filter matched more than MaxExportMemos and
	// the read phase stopped at the bound.
	Truncated bool
}

// Store is the slice of the store facade the export needs.
type Store interface {
	ListMemos(ctx context.Context, find *store.FindMemo) ([]*store.Memo, error)
}

// Exporter runs a filtered read and renders the review document. All rows are
// loaded before the first PDF byte is produced, so a read failure never leaves
// the caller with a half-written file.
type Exporter struct {
	store       Store
	instanceURL string
}

// NewExporter builds an Exporter whose source links point at instanceURL.
func NewExporter(store Store, instanceURL string) *Exporter {
	return &Exporter{store: store, instanceURL: strings.TrimRight(instanceURL, "/")}
}

// Write runs request against the caller's access scope and writes the complete
// PDF to w. It returns InvalidFilter or a read error before touching w; once
// rendering starts the document is buffered internally and written atomically.
func (e *Exporter) Write(ctx context.Context, request *Request, accessScope *store.MemoAccessScope, w io.Writer, generatedAt time.Time) (*Result, error) {
	find, err := request.ToFindMemo(accessScope)
	if err != nil {
		return nil, err
	}
	memos, err := e.store.ListMemos(ctx, find)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list memos")
	}
	result := &Result{}
	if len(memos) > MaxExportMemos {
		memos = memos[:MaxExportMemos]
		result.Truncated = true
	}
	// The store orders by created_ts with id as a descending tie-breaker;
	// re-sort here so equal timestamps follow ascending ID, giving a stable
	// order that does not depend on driver-specific tie handling.
	slices.SortStableFunc(memos, func(a, b *store.Memo) int {
		if a.CreatedTs != b.CreatedTs {
			if a.CreatedTs < b.CreatedTs {
				return -1
			}
			return 1
		}
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		default:
			return 0
		}
	})
	result.MemoCount = len(memos)

	// Render into a buffer first: the caller's writer only receives bytes when
	// the whole document is valid, so a render failure never delivers a partial
	// PDF.
	doc := e.buildDocument(memos, generatedAt.UTC().Truncate(time.Second))
	var buffer bytes.Buffer
	if err := memopdf.Write(&buffer, doc); err != nil {
		return nil, errors.Wrap(err, "failed to render PDF")
	}
	if _, err := io.Copy(w, &buffer); err != nil {
		return nil, errors.Wrap(err, "failed to write PDF")
	}
	return result, nil
}

// buildDocument turns the loaded memos into the styled PDF document.
func (e *Exporter) buildDocument(memos []*store.Memo, generatedAt time.Time) *memopdf.Document {
	doc := &memopdf.Document{
		Title:  documentTitle(generatedAt),
		Blocks: make([]memopdf.Block, 0, len(memos)*3+2),
	}
	if len(memos) == 0 {
		doc.Blocks = append(doc.Blocks, memopdf.Block{
			Kind:        memopdf.BlockBody,
			Text:        "No memos matched the selected time range and filters.",
			SpaceBefore: true,
		})
		return doc
	}
	for _, memo := range memos {
		doc.Blocks = append(doc.Blocks,
			memopdf.Block{Kind: memopdf.BlockTitle, Text: memoTitle(memo), SpaceBefore: true},
			memopdf.Block{Kind: memopdf.BlockBody, Text: truncateContent(memo.Content)},
			memopdf.Block{
				Kind: memopdf.BlockMeta,
				Text: memoMetaLine(memo, e.instanceURL),
				Link: &memopdf.Link{URL: sourceURL(e.instanceURL, memo.UID)},
			},
		)
	}
	return doc
}

// documentTitle names the review document with its generation instant.
func documentTitle(generatedAt time.Time) string {
	return "Memos review — " + memoexport.FormatTime(generatedAt.Unix())
}

// memoTitle gives each memo a stable heading built from its UID, so two memos
// sharing a timestamp still have distinct headings.
func memoTitle(memo *store.Memo) string {
	return "#" + memo.UID
}

// memoMetaLine carries the creation time and source URL on one line.
func memoMetaLine(memo *store.Memo, instanceURL string) string {
	return memoexport.FormatTime(memo.CreatedTs) + "  " + sourceURL(instanceURL, memo.UID)
}

// truncateContent bounds one memo's rendered bytes while keeping the output
// valid UTF-8 and preserving paragraph structure inside the limit.
func truncateContent(content string) string {
	if len(content) <= MaxContentBytes {
		return content
	}
	cut := MaxContentBytes
	for !utf8.RuneStart(content[cut]) {
		cut--
	}
	return strings.TrimRight(content[:cut], " \t\n") + truncationMarker
}

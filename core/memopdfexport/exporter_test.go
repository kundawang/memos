package memopdfexport

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/usememos/memos/internal/memopdf"
	"github.com/usememos/memos/store"
)

// fakeStore returns a scripted memo list and records the last query.
type fakeStore struct {
	memos []*store.Memo
	last  *store.FindMemo
	err   error
}

func (f *fakeStore) ListMemos(_ context.Context, find *store.FindMemo) ([]*store.Memo, error) {
	f.last = find
	if f.err != nil {
		return nil, f.err
	}
	return f.memos, nil
}

func scope() *store.MemoAccessScope {
	id := int32(7)
	return &store.MemoAccessScope{UserID: &id, AllowPublic: true, AllowProtected: true}
}

func TestParseRequest(t *testing.T) {
	t.Run("empty values yield an open request", func(t *testing.T) {
		request, err := ParseRequest("", "", "", "")
		require.NoError(t, err)
		require.Empty(t, request.Tag)
		require.Nil(t, request.From)
		require.Nil(t, request.To)
	})

	t.Run("bare dates and rfc3339 timestamps", func(t *testing.T) {
		request, err := ParseRequest("review", "2026-03-01", "2026-03-31", "")
		require.NoError(t, err)
		require.Equal(t, "review", request.Tag)
		require.Equal(t, "2026-03-01T00:00:00Z", request.From.Format(time.RFC3339))
		// A bare end date spans the whole day, not its first second.
		require.Equal(t, "2026-03-31T23:59:59Z", request.To.Format(time.RFC3339))

		timed, err := ParseRequest("", "", "2026-03-31T23:59:59Z", "")
		require.NoError(t, err)
		require.Equal(t, "2026-03-31T23:59:59Z", timed.To.Format(time.RFC3339))
	})

	t.Run("illegal dates are refused", func(t *testing.T) {
		_, err := ParseRequest("", "03/01/2026", "", "")
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid from date")

		_, err = ParseRequest("", "", "not-a-date", "")
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid to date")
	})

	t.Run("reversed range is refused", func(t *testing.T) {
		_, err := ParseRequest("", "2026-04-01", "2026-03-01", "")
		require.ErrorContains(t, err, "from date must not be after to date")
	})
}

func TestToFindMemoBuildsCombinedCELFilter(t *testing.T) {
	request, err := ParseRequest("审阅", "2026-03-01", "2026-03-31T23:59:59Z", `content.contains("离线")`)
	require.NoError(t, err)
	find, err := request.ToFindMemo(scope())
	require.NoError(t, err)

	require.Len(t, find.Filters, 1)
	filter := find.Filters[0]
	require.Contains(t, filter, `tag in ["审阅"]`)
	require.Contains(t, filter, `created_ts >= timestamp("2026-03-01T00:00:00Z")`)
	require.Contains(t, filter, `created_ts <= timestamp("2026-03-31T23:59:59Z")`)
	require.Contains(t, filter, `(content.contains("离线"))`)
	require.True(t, find.OrderByTimeAsc)
	require.NotNil(t, find.Access)
	require.Equal(t, MaxExportMemos+1, *find.Limit)
}

func TestExporterWritesStableOrderedDocumentWithLinks(t *testing.T) {
	base := time.Date(2026, 3, 2, 14, 5, 11, 0, time.UTC).Unix()
	memories := []*store.Memo{
		{ID: 3, UID: "uid-three", CreatorID: 7, CreatedTs: base, RowStatus: store.Normal, Content: "third row, same timestamp", Visibility: store.Private},
		{ID: 1, UID: "uid-one", CreatorID: 7, CreatedTs: base, RowStatus: store.Normal, Content: "第一条中文备忘录 #审阅", Visibility: store.Private},
		{ID: 2, UID: "uid-two", CreatorID: 7, CreatedTs: base - 100, RowStatus: store.Normal, Content: "earlier note", Visibility: store.Private},
	}
	fake := &fakeStore{memos: memories}
	exporter := NewExporter(fake, "http://localhost:8080/")

	var buffer bytes.Buffer
	result, err := exporter.Write(context.Background(), &Request{}, scope(), &buffer, time.Now())
	require.NoError(t, err)
	require.Equal(t, 3, result.MemoCount)
	require.False(t, result.Truncated)
	require.True(t, bytes.HasPrefix(buffer.Bytes(), []byte("%PDF-1.4")))

	pages := memopdf.ExtractTextForTest(buffer.Bytes())
	joined := strings.Join(pages, "\n")
	// Stable order: earlier timestamp first, then ascending ID on ties.
	idxTwo := strings.Index(joined, "#uid-two")
	idxOne := strings.Index(joined, "#uid-one")
	idxThree := strings.Index(joined, "#uid-three")
	require.Greater(t, idxTwo, -1)
	require.Less(t, idxTwo, idxOne)
	require.Less(t, idxOne, idxThree)
	require.Contains(t, joined, "第一条中文备忘录 #审阅")
	require.Contains(t, joined, "2026-03-02T14:05:11Z")

	links := memopdf.ExtractLinksForTest(buffer.Bytes())
	require.Equal(t, []string{
		"http://localhost:8080/memos/uid-two",
		"http://localhost:8080/memos/uid-one",
		"http://localhost:8080/memos/uid-three",
	}, links)
}

func TestExporterEmptyResultHasExplicitMessage(t *testing.T) {
	exporter := NewExporter(&fakeStore{memos: nil}, "http://localhost:8080")
	var buffer bytes.Buffer
	result, err := exporter.Write(context.Background(), &Request{}, scope(), &buffer, time.Now())
	require.NoError(t, err)
	require.Zero(t, result.MemoCount)

	pages := memopdf.ExtractTextForTest(buffer.Bytes())
	require.Contains(t, strings.Join(pages, "\n"), "No memos matched the selected time range and filters.")
}

func TestExporterTruncatesOversizedContent(t *testing.T) {
	long := strings.Repeat("x", MaxContentBytes+500)
	exporter := NewExporter(&fakeStore{memos: []*store.Memo{
		{ID: 1, UID: "uid-long", CreatorID: 7, CreatedTs: 1, RowStatus: store.Normal, Content: long, Visibility: store.Private},
	}}, "http://localhost:8080")

	var buffer bytes.Buffer
	_, err := exporter.Write(context.Background(), &Request{}, scope(), &buffer, time.Now())
	require.NoError(t, err)
	joined := strings.Join(memopdf.ExtractTextForTest(buffer.Bytes()), "\n")
	require.Contains(t, joined, "[truncated]")
}

func TestExporterHonorsMemoBound(t *testing.T) {
	memos := make([]*store.Memo, MaxExportMemos+5)
	for i := range memos {
		memos[i] = &store.Memo{ID: int32(i + 1), UID: "uid", CreatorID: 7, CreatedTs: int64(i), RowStatus: store.Normal, Content: "x", Visibility: store.Private}
	}
	exporter := NewExporter(&fakeStore{memos: memos}, "http://localhost:8080")
	var buffer bytes.Buffer
	result, err := exporter.Write(context.Background(), &Request{}, scope(), &buffer, time.Now())
	require.NoError(t, err)
	require.True(t, result.Truncated)
	require.Equal(t, MaxExportMemos, result.MemoCount)
}

func TestExporterPropagatesReadFailureWithoutWriting(t *testing.T) {
	exporter := NewExporter(&fakeStore{err: context.DeadlineExceeded}, "http://localhost:8080")
	var buffer bytes.Buffer
	_, err := exporter.Write(context.Background(), &Request{}, scope(), &buffer, time.Now())
	require.Error(t, err)
	require.Zero(t, buffer.Len(), "a read failure must not reach the writer")
}

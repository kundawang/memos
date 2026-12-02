package test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/usememos/memos/core/memopdfexport"
	"github.com/usememos/memos/internal/memopdf"
	apipb "github.com/usememos/memos/proto/gen/api"
	"github.com/usememos/memos/store"
)

// pdfReviewFixture is the fixed scenario the acceptance test asserts on: two
// Spaces, memos sharing one timestamp, Chinese text, and a long paragraph.
type pdfReviewFixture struct {
	ts        *TestService
	owner     *store.User
	ownerCtx  context.Context
	member    *store.User
	memberCtx context.Context
	spaceA    *store.Space
	spaceB    *store.Space
	// uids created with one shared timestamp, in ascending ID order.
	sharedUIDs []string
}

const pdfReviewTimestamp = "2026-03-02T14:05:11Z"

func buildPDFReviewFixture(t *testing.T) *pdfReviewFixture {
	t.Helper()
	ts := NewTestService(t)
	ctx := context.Background()

	owner, err := ts.CreateRegularUser(ctx, "pdf-owner")
	require.NoError(t, err)
	member, err := ts.CreateRegularUser(ctx, "pdf-reviewer")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	memberCtx := ts.CreateUserContext(ctx, member.ID)

	spaceA, err := ts.Store.CreateSpace(ctx, &store.Space{UID: "pdf-space-a", Title: "审阅空间甲"}, owner.ID)
	require.NoError(t, err)
	spaceB, err := ts.Store.CreateSpace(ctx, &store.Space{UID: "pdf-space-b", Title: "审阅空间乙"}, owner.ID)
	require.NoError(t, err)
	// The reviewer starts as a member of both Spaces.
	for _, spaceID := range []int32{spaceA.ID, spaceB.ID} {
		_, err := ts.InviteAndAcceptSpaceMember(ctx, &store.SpaceMember{
			SpaceID: spaceID, UserID: member.ID, Role: store.SpaceMemberRoleUser,
		}, owner.ID)
		require.NoError(t, err)
	}

	shared := mustTime(t, pdfReviewTimestamp)
	nameA := "spaces/" + spaceA.UID
	nameB := "spaces/" + spaceB.UID
	longParagraph := strings.Repeat("这是一段需要离线审阅的长段落，覆盖换行与分页行为。", 40)

	// Three memos with the identical timestamp; creation order fixes IDs.
	first, err := ts.Service.CreateMemo(ownerCtx, &apipb.CreateMemoRequest{
		MemoId: "pdf-memo-001",
		Memo: &apipb.Memo{
			Content:    "第一条备忘录，带标签 #审阅",
			Visibility: apipb.Visibility_SPACE,
			Space:      &nameA,
			CreateTime: timestamppb.New(shared),
		},
	})
	require.NoError(t, err)
	second, err := ts.Service.CreateMemo(ownerCtx, &apipb.CreateMemoRequest{
		MemoId: "pdf-memo-002",
		Memo: &apipb.Memo{
			Content:    "第二条备忘录，同样带标签 #审阅\n\n" + longParagraph,
			Visibility: apipb.Visibility_SPACE,
			Space:      &nameB,
			CreateTime: timestamppb.New(shared),
		},
	})
	require.NoError(t, err)
	third, err := ts.Service.CreateMemo(ownerCtx, &apipb.CreateMemoRequest{
		MemoId: "pdf-memo-003",
		Memo: &apipb.Memo{
			Content:    "第三条备忘录，没有目标标签",
			Visibility: apipb.Visibility_SPACE,
			Space:      &nameA,
			CreateTime: timestamppb.New(shared),
		},
	})
	require.NoError(t, err)

	// An out-of-range memo that every time-bounded export must exclude.
	_, err = ts.Service.CreateMemo(ownerCtx, &apipb.CreateMemoRequest{
		MemoId: "pdf-memo-004",
		Memo: &apipb.Memo{
			Content:    "范围之外的备忘录 #审阅",
			Visibility: apipb.Visibility_SPACE,
			Space:      &nameA,
			CreateTime: timestamppb.New(mustTime(t, "2026-01-10T08:00:00Z")),
		},
	})
	require.NoError(t, err)

	return &pdfReviewFixture{
		ts: ts, owner: owner, ownerCtx: ownerCtx, member: member, memberCtx: memberCtx,
		spaceA: spaceA, spaceB: spaceB,
		sharedUIDs: []string{extractMemoUID(t, first.Name), extractMemoUID(t, second.Name), extractMemoUID(t, third.Name)},
	}
}

func extractMemoUID(t *testing.T, name string) string {
	t.Helper()
	const prefix = "memos/"
	require.True(t, strings.HasPrefix(name, prefix))
	return strings.TrimPrefix(name, prefix)
}

func exportReviewPDF(t *testing.T, fixture *pdfReviewFixture, request *memopdfexport.Request) []byte {
	t.Helper()
	var buffer bytes.Buffer
	result, err := fixture.ts.Service.WriteFilteredMemoPDF(fixture.memberCtx, request, &buffer, time.Now())
	require.NoError(t, err)
	require.NotNil(t, result)
	return buffer.Bytes()
}

// TestFilteredPDFExportAcceptance drives the required acceptance scenario:
// fixed memos across two Spaces, one shared timestamp, Chinese and long-form
// text, with text, page order, links, empty results and permission exclusion
// all asserted on the produced PDF.
func TestFilteredPDFExportAcceptance(t *testing.T) {
	fixture := buildPDFReviewFixture(t)
	defer fixture.ts.Cleanup()

	request, err := memopdfexport.ParseRequest("审阅", "2026-03-01", "2026-03-31T23:59:59Z", "")
	require.NoError(t, err)
	pdf := exportReviewPDF(t, fixture, request)
	require.True(t, bytes.HasPrefix(pdf, []byte("%PDF-1.4")))

	pages := memopdf.ExtractTextForTest(pdf)
	require.NotEmpty(t, pages)
	joined := strings.Join(pages, "\n")

	// Only the two tagged, in-range memos appear.
	require.Contains(t, joined, "第一条备忘录，带标签")
	require.Contains(t, joined, "第二条备忘录，同样带标签")
	require.Contains(t, joined, "这是一段需要离线审阅的长段落")
	require.NotContains(t, joined, "第三条备忘录")
	require.NotContains(t, joined, "范围之外的备忘录")

	// Stable order under an equal timestamp: ascending ID, so 001 before 002.
	idxFirst := strings.Index(joined, "#"+fixture.sharedUIDs[0])
	idxSecond := strings.Index(joined, "#"+fixture.sharedUIDs[1])
	require.Greater(t, idxFirst, -1)
	require.Less(t, idxFirst, idxSecond)

	// Timestamp and source link accompany each memo.
	require.Contains(t, joined, pdfReviewTimestamp)
	links := memopdf.ExtractLinksForTest(pdf)
	require.Equal(t, []string{
		"http://localhost:8080/memos/" + fixture.sharedUIDs[0],
		"http://localhost:8080/memos/" + fixture.sharedUIDs[1],
	}, links)
}

func TestFilteredPDFExportEmptyResult(t *testing.T) {
	fixture := buildPDFReviewFixture(t)
	defer fixture.ts.Cleanup()

	request, err := memopdfexport.ParseRequest("不存在的标签", "", "", "")
	require.NoError(t, err)
	pdf := exportReviewPDF(t, fixture, request)
	joined := strings.Join(memopdf.ExtractTextForTest(pdf), "\n")
	require.Contains(t, joined, "No memos matched the selected time range and filters.")
	require.Empty(t, memopdf.ExtractLinksForTest(pdf))
}

func TestFilteredPDFExportRejectsIllegalDates(t *testing.T) {
	fixture := buildPDFReviewFixture(t)
	defer fixture.ts.Cleanup()

	_, err := memopdfexport.ParseRequest("", "2026-13-40", "", "")
	require.Error(t, err)
	_, err = memopdfexport.ParseRequest("", "03/01/2026", "", "")
	require.Error(t, err)
}

// TestFilteredPDFExportExcludesMemosAfterSpaceAccessChanges verifies the
// cross-Space permission requirement: a SPACE-audience memo the reviewer
// could read disappears once their membership ends, while the other Space
// stays visible. The access predicate is re-evaluated per export, so no stale
// permission survives.
func TestFilteredPDFExportExcludesMemosAfterSpaceAccessChanges(t *testing.T) {
	fixture := buildPDFReviewFixture(t)
	defer fixture.ts.Cleanup()
	ctx := context.Background()

	// Before the change both Spaces' tagged memos are visible to the reviewer.
	request, err := memopdfexport.ParseRequest("审阅", "2026-03-01", "2026-03-31T23:59:59Z", "")
	require.NoError(t, err)
	before := exportReviewPDF(t, fixture, request)
	require.Contains(t, strings.Join(memopdf.ExtractTextForTest(before), "\n"), "第一条备忘录")
	require.Contains(t, strings.Join(memopdf.ExtractTextForTest(before), "\n"), "第二条备忘录")

	// Revoke the reviewer's membership in Space B, which holds memo 002.
	require.NoError(t, fixture.ts.Store.DeleteSpaceMember(ctx,
		&store.DeleteSpaceMember{SpaceID: fixture.spaceB.ID, UserID: fixture.member.ID}, fixture.owner.ID))

	after := exportReviewPDF(t, fixture, request)
	joined := strings.Join(memopdf.ExtractTextForTest(after), "\n")
	require.Contains(t, joined, "第一条备忘录", "Space A membership is untouched")
	require.NotContains(t, joined, "第二条备忘录", "the lost Space B memo is excluded")
	require.NotContains(t, joined, fixture.sharedUIDs[1])
	links := memopdf.ExtractLinksForTest(after)
	require.Equal(t, []string{"http://localhost:8080/memos/" + fixture.sharedUIDs[0]}, links)
}

func TestFilteredPDFExportRequiresAuthentication(t *testing.T) {
	fixture := buildPDFReviewFixture(t)
	defer fixture.ts.Cleanup()

	var buffer bytes.Buffer
	anonymous := context.Background()
	_, err := fixture.ts.Service.WriteFilteredMemoPDF(anonymous, &memopdfexport.Request{}, &buffer, time.Now())
	require.Error(t, err)
	require.Zero(t, buffer.Len())
}

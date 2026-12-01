package test

import (
	"bytes"
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/usememos/memos/core/memoexport"
	apipb "github.com/usememos/memos/proto/gen/api"
	"github.com/usememos/memos/store"
)

// Fixed two-memo confirmation scenario. The archive always carries exactly
// two records: cfm-target-1 already exists for the importing admin at plan
// time; cfm-new-2 does not. The UIDs themselves are package vars below so
// store lookups can pass their addresses.
const (
	confirmationOtherUID             = "cfm-other-9"
	confirmationArchiveTargetContent = "Archive content for the fixed target memo."
	confirmationArchiveNewContent    = "Archive content for the fixed new memo."
	confirmationOtherArchiveContent  = "Archive content for the other archive."
	confirmationStaleReason          = "MEMO_IMPORT_PLAN_STALE"
)

// confirmationTargetUID and confirmationNewUID are variables so store
// lookups can take their address as *string UIDs.
var (
	confirmationTargetUID = "cfm-target-1"
	confirmationNewUID    = "cfm-new-2"
)

// buildConfirmationTwoMemoArchive writes the fixed two-memo archive used by
// the confirmation-token tests.
func buildConfirmationTwoMemoArchive(t *testing.T) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := memoexport.NewWriter(&buffer, mustTime(t, "2026-05-01T00:00:00Z"))
	require.NoError(t, writer.WriteManifest(&memoexport.Manifest{
		Format:        memoexport.Format,
		FormatVersion: memoexport.FormatVersion,
		Generator:     memoexport.Generator{Name: "confirmation-test", Version: "1"},
		ExportTime:    "2026-05-01T00:00:00Z",
		Scope:         memoexport.Scope{Kind: memoexport.ScopeKindUser, User: &memoexport.ScopeUser{Username: "cfm-admin"}},
	}))
	records := []struct {
		uid     string
		content string
		update  string
	}{
		{confirmationTargetUID, confirmationArchiveTargetContent, "2026-05-01T01:00:00Z"},
		{confirmationNewUID, confirmationArchiveNewContent, "2026-05-01T02:00:00Z"},
	}
	for _, record := range records {
		memoRecord := &memoexport.Memo{
			UID:         record.uid,
			Creator:     "cfm-admin",
			CreateTime:  "2026-05-01T00:00:00Z",
			UpdateTime:  record.update,
			State:       "NORMAL",
			Visibility:  "PRIVATE",
			ContentPath: memoexport.ContentPath(record.uid),
		}
		require.NoError(t, writer.WriteMemo(memoRecord, []byte(record.content)))
	}
	require.NoError(t, writer.Close())
	return buffer.Bytes()
}

// buildConfirmationOtherArchive writes a different single-memo archive so a
// token minted for the two-memo archive cannot be reused against it.
func buildConfirmationOtherArchive(t *testing.T) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := memoexport.NewWriter(&buffer, mustTime(t, "2026-05-02T00:00:00Z"))
	require.NoError(t, writer.WriteManifest(&memoexport.Manifest{
		Format:        memoexport.Format,
		FormatVersion: memoexport.FormatVersion,
		Generator:     memoexport.Generator{Name: "confirmation-test", Version: "1"},
		ExportTime:    "2026-05-02T00:00:00Z",
		Scope:         memoexport.Scope{Kind: memoexport.ScopeKindUser, User: &memoexport.ScopeUser{Username: "cfm-admin"}},
	}))
	record := &memoexport.Memo{
		UID:         confirmationOtherUID,
		Creator:     "cfm-admin",
		CreateTime:  "2026-05-02T00:00:00Z",
		UpdateTime:  "2026-05-02T00:30:00Z",
		State:       "NORMAL",
		Visibility:  "PRIVATE",
		ContentPath: memoexport.ContentPath(confirmationOtherUID),
	}
	require.NoError(t, writer.WriteMemo(record, []byte(confirmationOtherArchiveContent)))
	require.NoError(t, writer.Close())
	return buffer.Bytes()
}

// planConfirmationUpload stages data in one Spec call and finishes it with
// validate_only, returning the plan (with token) and the upload id.
func planConfirmationUpload(ctx context.Context, t *testing.T, ts *TestService, name string, data []byte, policy apipb.ImportMemosRequest_ConflictPolicy) (*apipb.ImportMemosPlan, string) {
	t.Helper()
	response, err := ts.Service.ImportMemos(ctx, &apipb.ImportMemosRequest{
		Name:           name,
		Upload:         &apipb.ImportMemosRequest_Spec{Spec: &apipb.ImportMemosSpec{TotalSize: int64(len(data))}},
		Data:           data,
		FinishWrite:    true,
		ValidateOnly:   true,
		ConflictPolicy: policy,
	})
	require.NoError(t, err)
	plan := response.GetPlan()
	require.NotNil(t, plan, "validate-only finish must return a plan")
	require.NotEmpty(t, plan.GetConfirmationToken(), "the plan must carry a confirmation token")
	return plan, response.GetUploadId()
}

// replanConfirmationUpload requests another plan (and fresh token) on an
// already staged upload without resending bytes.
func replanConfirmationUpload(ctx context.Context, t *testing.T, ts *TestService, name, uploadID string, size int, policy apipb.ImportMemosRequest_ConflictPolicy) (*apipb.ImportMemosPlan, string) {
	t.Helper()
	response, err := ts.Service.ImportMemos(ctx, &apipb.ImportMemosRequest{
		Name:           name,
		Upload:         &apipb.ImportMemosRequest_UploadId{UploadId: uploadID},
		WriteOffset:    int64(size),
		FinishWrite:    true,
		ValidateOnly:   true,
		ConflictPolicy: policy,
	})
	require.NoError(t, err)
	plan := response.GetPlan()
	require.NotNil(t, plan)
	require.NotEmpty(t, plan.GetConfirmationToken())
	return plan, plan.GetConfirmationToken()
}

func confirmationCommitRequest(name, uploadID string, size int, policy apipb.ImportMemosRequest_ConflictPolicy, token string) *apipb.ImportMemosRequest {
	return &apipb.ImportMemosRequest{
		Name:              name,
		Upload:            &apipb.ImportMemosRequest_UploadId{UploadId: uploadID},
		WriteOffset:       int64(size),
		FinishWrite:       true,
		ConflictPolicy:    policy,
		ConfirmationToken: token,
	}
}

//go:fix inline
func confirmationErrorReason(err error) string {
	if err == nil {
		return ""
	}
	for _, detail := range status.Convert(err).Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok {
			return info.GetReason()
		}
	}
	return ""
}

func countConfirmationMemos(ctx context.Context, t *testing.T, ts *TestService) int {
	t.Helper()
	memos, err := ts.Store.ListMemos(ctx, &store.FindMemo{})
	require.NoError(t, err)
	return len(memos)
}

func countConfirmationAttachments(ctx context.Context, t *testing.T, ts *TestService) int {
	t.Helper()
	attachments, err := ts.Store.ListAttachments(ctx, &store.FindAttachment{})
	require.NoError(t, err)
	return len(attachments)
}

func requireArchiveContentAbsent(ctx context.Context, t *testing.T, ts *TestService, contents ...string) {
	t.Helper()
	memos, err := ts.Store.ListMemos(ctx, &store.FindMemo{})
	require.NoError(t, err)
	for _, memo := range memos {
		for _, content := range contents {
			require.NotEqual(t, content, memo.Content, "rejected import wrote archive content")
		}
	}
}

// TestMemoImportConfirmationStalePlanRejectsBeforeWrites is the required
// two-memo concurrency scenario: after the plan is previewed, a target memo
// is modified by another admin and the UID the plan called new is created by
// another user. The token-bearing commit must fail before any import write,
// leave the drifted state intact, and the old token must stay rejected; a
// fresh plan then commits and reports against the new state.
func TestMemoImportConfirmationStalePlanRejectsBeforeWrites(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()
	t.Cleanup(ts.Service.CloseUploads)
	ctx := context.Background()

	admin, err := ts.CreateHostUser(ctx, "cfm-admin")
	require.NoError(t, err)
	adminCtx := ts.CreateUserContext(ctx, admin.ID)
	editor, err := ts.CreateHostUser(ctx, "cfm-editor")
	require.NoError(t, err)
	editorCtx := ts.CreateUserContext(ctx, editor.ID)
	intruder, err := ts.CreateRegularUser(ctx, "cfm-creator")
	require.NoError(t, err)
	creatorCtx := ts.CreateUserContext(ctx, intruder.ID)
	name := userName(admin)

	archive := buildConfirmationTwoMemoArchive(t)

	// The first fixed memo already exists and belongs to the importing admin.
	target, err := ts.Service.CreateMemo(adminCtx, &apipb.CreateMemoRequest{
		MemoId: confirmationTargetUID,
		Memo:   &apipb.Memo{Content: "Fixed target content before the plan.", Visibility: apipb.Visibility_PRIVATE},
	})
	require.NoError(t, err)

	plan, uploadID := planConfirmationUpload(adminCtx, t, ts, name, archive, apipb.ImportMemosRequest_SKIP)
	require.EqualValues(t, 2, plan.MemoCount)
	require.EqualValues(t, 1, plan.Existing)
	require.EqualValues(t, 1, plan.New)
	require.Zero(t, plan.Renamed)
	oldToken := plan.GetConfirmationToken()

	require.Equal(t, 1, countConfirmationMemos(ctx, t, ts))
	require.Equal(t, 0, countConfirmationAttachments(ctx, t, ts))

	// Concurrently drift both premises the token binds. SQLite WAL serializes
	// the two tiny writes; both must land before the commit is attempted.
	var wg sync.WaitGroup
	var modifyErr, createErr error
	wg.Go(func() {
		_, modifyErr = ts.Service.UpdateMemo(editorCtx, &apipb.UpdateMemoRequest{
			Memo:       &apipb.Memo{Name: target.Name, Content: "Fixed target content modified concurrently."},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"content"}},
		})
	})
	wg.Go(func() {
		_, createErr = ts.Service.CreateMemo(creatorCtx, &apipb.CreateMemoRequest{
			MemoId: confirmationNewUID,
			Memo:   &apipb.Memo{Content: "Concurrent creation claimed the new UID.", Visibility: apipb.Visibility_PRIVATE},
		})
	})
	wg.Wait()
	require.NoError(t, modifyErr)
	require.NoError(t, createErr)
	require.Equal(t, 2, countConfirmationMemos(ctx, t, ts), "the concurrent create added exactly one memo row")

	// The confirmed submission is rejected with a stale-plan error...
	response, err := ts.Service.ImportMemos(adminCtx, confirmationCommitRequest(name, uploadID, len(archive), apipb.ImportMemosRequest_SKIP, oldToken))
	require.Error(t, err)
	require.Nil(t, response)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, err.Error(), "plan is stale")
	require.Equal(t, confirmationStaleReason, confirmationErrorReason(err))

	// ...and retrying the same expired-by-drift token is rejected again.
	response, err = ts.Service.ImportMemos(adminCtx, confirmationCommitRequest(name, uploadID, len(archive), apipb.ImportMemosRequest_SKIP, oldToken))
	require.Error(t, err)
	require.Nil(t, response)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// Zero partial import writes: row and attachment counts are unchanged by
	// the rejected commits, and neither archive content reached the store.
	require.Equal(t, 2, countConfirmationMemos(ctx, t, ts))
	require.Equal(t, 0, countConfirmationAttachments(ctx, t, ts))
	requireArchiveContentAbsent(ctx, t, ts, confirmationArchiveTargetContent, confirmationArchiveNewContent)

	// The concurrent modifications are exactly the state that remains.
	updatedTarget, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &confirmationTargetUID})
	require.NoError(t, err)
	require.NotNil(t, updatedTarget)
	require.Equal(t, "Fixed target content modified concurrently.", updatedTarget.Content)
	require.Equal(t, admin.ID, updatedTarget.CreatorID)
	grabbed, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &confirmationNewUID})
	require.NoError(t, err)
	require.NotNil(t, grabbed)
	require.Equal(t, intruder.ID, grabbed.CreatorID)

	// A fresh plan against the drifted state classifies the intruder-owned
	// UID as Renamed. Its token commits normally: the rejected upload stayed
	// usable, and the report reflects the confirmed new plan.
	freshPlan, freshToken := replanConfirmationUpload(adminCtx, t, ts, name, uploadID, len(archive), apipb.ImportMemosRequest_SKIP)
	require.EqualValues(t, 1, freshPlan.Existing)
	require.EqualValues(t, 1, freshPlan.Renamed)
	require.Zero(t, freshPlan.New)

	commitResponse, err := ts.Service.ImportMemos(adminCtx, confirmationCommitRequest(name, uploadID, len(archive), apipb.ImportMemosRequest_SKIP, freshToken))
	require.NoError(t, err)
	report := commitResponse.GetReport()
	require.NotNil(t, report)
	require.EqualValues(t, 1, report.Skipped)
	require.EqualValues(t, 1, report.Created)
	require.Zero(t, report.Updated+report.Failed)
	require.Empty(t, report.Failures)
	require.Equal(t, 3, countConfirmationMemos(ctx, t, ts))

	// SKIP left the concurrently edited target untouched.
	updatedTarget, err = ts.Store.GetMemo(ctx, &store.FindMemo{UID: &confirmationTargetUID})
	require.NoError(t, err)
	require.Equal(t, "Fixed target content modified concurrently.", updatedTarget.Content)
	// The archive's second memo landed under a fresh UID owned by the admin,
	// because the colliding UID belongs to another account.
	var importedNew *store.Memo
	adminMemos, err := ts.Store.ListMemos(ctx, &store.FindMemo{CreatorID: &admin.ID})
	require.NoError(t, err)
	for _, memo := range adminMemos {
		if memo.Content == confirmationArchiveNewContent {
			importedNew = memo
		}
	}
	require.NotNil(t, importedNew)
	require.NotEqual(t, confirmationNewUID, importedNew.UID)
}

// TestMemoImportConfirmationCommitReport verifies the happy path with a
// token: SKIP reports one create and one skip; a matching REPLACE plan
// updates both fixed memos; changing the policy after the plan is refused
// with no write.
func TestMemoImportConfirmationCommitReport(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()
	t.Cleanup(ts.Service.CloseUploads)
	ctx := context.Background()

	admin, err := ts.CreateHostUser(ctx, "cfm-happy")
	require.NoError(t, err)
	adminCtx := ts.CreateUserContext(ctx, admin.ID)
	name := userName(admin)
	archive := buildConfirmationTwoMemoArchive(t)

	_, err = ts.Service.CreateMemo(adminCtx, &apipb.CreateMemoRequest{
		MemoId: confirmationTargetUID,
		Memo:   &apipb.Memo{Content: "Owner target content under SKIP.", Visibility: apipb.Visibility_PRIVATE},
	})
	require.NoError(t, err)

	t.Run("skip token commit reports created and skipped", func(t *testing.T) {
		plan, uploadID := planConfirmationUpload(adminCtx, t, ts, name, archive, apipb.ImportMemosRequest_SKIP)
		response, err := ts.Service.ImportMemos(adminCtx, confirmationCommitRequest(name, uploadID, len(archive), apipb.ImportMemosRequest_SKIP, plan.GetConfirmationToken()))
		require.NoError(t, err)
		report := response.GetReport()
		require.NotNil(t, report)
		require.EqualValues(t, 1, report.Created)
		require.EqualValues(t, 1, report.Skipped)
		require.Zero(t, report.Updated)
		require.Zero(t, report.Failed)
		require.Empty(t, report.Failures)

		target, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &confirmationTargetUID})
		require.NoError(t, err)
		require.Equal(t, "Owner target content under SKIP.", target.Content, "SKIP must leave the existing target untouched")
		created, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &confirmationNewUID})
		require.NoError(t, err)
		require.NotNil(t, created)
		require.Equal(t, confirmationArchiveNewContent, created.Content)
		require.Equal(t, admin.ID, created.CreatorID)

		// A later call for the completed upload replays the same report.
		replay, err := ts.Service.ImportMemos(adminCtx, confirmationCommitRequest(name, uploadID, len(archive), apipb.ImportMemosRequest_SKIP, plan.GetConfirmationToken()))
		require.NoError(t, err)
		require.EqualValues(t, report.Created, replay.GetReport().Created)
		require.EqualValues(t, report.Skipped, replay.GetReport().Skipped)
	})

	t.Run("replace token commit updates both fixed memos", func(t *testing.T) {
		plan, uploadID := planConfirmationUpload(adminCtx, t, ts, name, archive, apipb.ImportMemosRequest_REPLACE)
		require.EqualValues(t, 2, plan.Existing)
		require.Zero(t, plan.New)
		response, err := ts.Service.ImportMemos(adminCtx, confirmationCommitRequest(name, uploadID, len(archive), apipb.ImportMemosRequest_REPLACE, plan.GetConfirmationToken()))
		require.NoError(t, err)
		report := response.GetReport()
		require.NotNil(t, report)
		require.EqualValues(t, 2, report.Updated)
		require.Zero(t, report.Created+report.Skipped+report.Failed)
		require.Empty(t, report.Failures)

		target, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &confirmationTargetUID})
		require.NoError(t, err)
		require.Equal(t, confirmationArchiveTargetContent, target.Content)
		created, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &confirmationNewUID})
		require.NoError(t, err)
		require.Equal(t, confirmationArchiveNewContent, created.Content)
	})

	t.Run("policy change after plan is rejected with zero writes", func(t *testing.T) {
		before, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &confirmationTargetUID})
		require.NoError(t, err)
		plan, uploadID := planConfirmationUpload(adminCtx, t, ts, name, archive, apipb.ImportMemosRequest_SKIP)

		response, err := ts.Service.ImportMemos(adminCtx, confirmationCommitRequest(name, uploadID, len(archive), apipb.ImportMemosRequest_REPLACE, plan.GetConfirmationToken()))
		require.Error(t, err)
		require.Nil(t, response)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Contains(t, err.Error(), "conflict policy changed")
		require.Equal(t, confirmationStaleReason, confirmationErrorReason(err))

		after, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &confirmationTargetUID})
		require.NoError(t, err)
		require.Equal(t, before.Content, after.Content, "a policy-mismatched commit must not write")
	})
}

// TestMemoImportWithoutConfirmationTokenKeepsLegacyBehavior proves old
// clients that never send a token keep the unconditional current-state
// import, including after a plan preview.
func TestMemoImportWithoutConfirmationTokenKeepsLegacyBehavior(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()
	t.Cleanup(ts.Service.CloseUploads)
	ctx := context.Background()

	admin, err := ts.CreateHostUser(ctx, "cfm-legacy")
	require.NoError(t, err)
	adminCtx := ts.CreateUserContext(ctx, admin.ID)
	name := userName(admin)
	archive := buildConfirmationTwoMemoArchive(t)

	target, err := ts.Service.CreateMemo(adminCtx, &apipb.CreateMemoRequest{
		MemoId: confirmationTargetUID,
		Memo:   &apipb.Memo{Content: "Legacy target before edit.", Visibility: apipb.Visibility_PRIVATE},
	})
	require.NoError(t, err)
	_, uploadID := planConfirmationUpload(adminCtx, t, ts, name, archive, apipb.ImportMemosRequest_SKIP)

	_, err = ts.Service.UpdateMemo(adminCtx, &apipb.UpdateMemoRequest{
		Memo:       &apipb.Memo{Name: target.Name, Content: "Legacy target edited after preview."},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"content"}},
	})
	require.NoError(t, err)

	response, err := ts.Service.ImportMemos(adminCtx, &apipb.ImportMemosRequest{
		Name:           name,
		Upload:         &apipb.ImportMemosRequest_UploadId{UploadId: uploadID},
		WriteOffset:    int64(len(archive)),
		FinishWrite:    true,
		ConflictPolicy: apipb.ImportMemosRequest_SKIP,
	})
	require.NoError(t, err)
	report := response.GetReport()
	require.NotNil(t, report)
	require.EqualValues(t, 1, report.Skipped)
	require.EqualValues(t, 1, report.Created)
	require.Zero(t, report.Failed)

	got, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &confirmationTargetUID})
	require.NoError(t, err)
	require.Equal(t, "Legacy target edited after preview.", got.Content, "untokenized import keeps legacy current-state semantics")
}

// TestMemoImportConfirmationTokenBindings proves a token cannot be replayed
// across users, across archives, or after tampering.
func TestMemoImportConfirmationTokenBindings(t *testing.T) {
	ts := NewTestService(t)
	defer ts.Cleanup()
	t.Cleanup(ts.Service.CloseUploads)
	ctx := context.Background()

	admin, err := ts.CreateHostUser(ctx, "cfm-bind-owner")
	require.NoError(t, err)
	adminCtx := ts.CreateUserContext(ctx, admin.ID)
	other, err := ts.CreateRegularUser(ctx, "cfm-bind-thief")
	require.NoError(t, err)
	otherCtx := ts.CreateUserContext(ctx, other.ID)
	adminName := userName(admin)
	otherName := userName(other)

	archiveA := buildConfirmationTwoMemoArchive(t)
	planA, uploadA := planConfirmationUpload(adminCtx, t, ts, adminName, archiveA, apipb.ImportMemosRequest_SKIP)
	tokenA := planA.GetConfirmationToken()

	stageArchive := func(userCtx context.Context, name string, data []byte) string {
		response, err := ts.Service.ImportMemos(userCtx, &apipb.ImportMemosRequest{
			Name:   name,
			Upload: &apipb.ImportMemosRequest_Spec{Spec: &apipb.ImportMemosSpec{TotalSize: int64(len(data))}},
			Data:   data,
		})
		require.NoError(t, err)
		return response.GetUploadId()
	}

	t.Run("token is rejected for another user's own upload", func(t *testing.T) {
		uploadID := stageArchive(otherCtx, otherName, archiveA)
		response, err := ts.Service.ImportMemos(otherCtx, confirmationCommitRequest(otherName, uploadID, len(archiveA), apipb.ImportMemosRequest_SKIP, tokenA))
		require.Error(t, err)
		require.Nil(t, response)
		require.Equal(t, codes.PermissionDenied, status.Code(err))

		otherMemos, err := ts.Store.ListMemos(ctx, &store.FindMemo{CreatorID: &other.ID})
		require.NoError(t, err)
		require.Empty(t, otherMemos, "cross-user token must not import anything for the caller")
	})

	t.Run("token is rejected with a different archive", func(t *testing.T) {
		archiveB := buildConfirmationOtherArchive(t)
		uploadB := stageArchive(adminCtx, adminName, archiveB)
		response, err := ts.Service.ImportMemos(adminCtx, confirmationCommitRequest(adminName, uploadB, len(archiveB), apipb.ImportMemosRequest_SKIP, tokenA))
		require.Error(t, err)
		require.Nil(t, response)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Contains(t, err.Error(), "archive content changed")
		require.Equal(t, confirmationStaleReason, confirmationErrorReason(err))
		requireArchiveContentAbsent(ctx, t, ts, confirmationOtherArchiveContent)
	})

	t.Run("tampered token is rejected", func(t *testing.T) {
		response, err := ts.Service.ImportMemos(adminCtx, confirmationCommitRequest(adminName, uploadA, len(archiveA), apipb.ImportMemosRequest_SKIP, tokenA+"x"))
		require.Error(t, err)
		require.Nil(t, response)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.Equal(t, 0, countConfirmationMemos(ctx, t, ts), "tampered token must write nothing")
	})
}

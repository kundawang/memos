package test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/usememos/memos/core/attachmentcleanup"
	"github.com/usememos/memos/internal/testutil/fakes3"
	apipb "github.com/usememos/memos/proto/gen/api"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/server/api"
	"github.com/usememos/memos/store"
)

// cleanupLifecyclePolicy returns deterministic tuning for lifecycle tests:
// no backoff so a failed task is due on the next round, and a small retry
// budget so terminal dead-letter behavior is cheap.
func cleanupLifecyclePolicy() attachmentcleanup.Policy {
	policy := attachmentcleanup.DefaultPolicy()
	policy.BaseBackoff = 0
	policy.MaxBackoff = 0
	policy.MaxAttempts = 5
	policy.LeaseTimeout = time.Minute
	policy.Interval = time.Hour
	return policy
}

// runCleanupRound builds a brand-new runner over the same store — the test
// equivalent of restarting the server and running a cleanup round — and
// processes one batch.
func runCleanupRound(ctx context.Context, t *testing.T, ts *TestService, policies ...attachmentcleanup.Policy) attachmentcleanup.RoundReport {
	t.Helper()
	policy := cleanupLifecyclePolicy()
	if len(policies) > 0 {
		policy = policies[0]
	}
	runner := attachmentcleanup.NewRunner(ts.Store, policy)
	report, err := runner.RunOnce(ctx)
	require.NoError(t, err)
	return report
}

func listCleanupTasksForAttachment(ctx context.Context, t *testing.T, ts *TestService, attachmentUID string) []*store.AttachmentCleanupTask {
	t.Helper()
	tasks, err := ts.Store.ListAttachmentCleanupTasks(ctx, &store.FindAttachmentCleanupTask{AttachmentUID: &attachmentUID})
	require.NoError(t, err)
	return tasks
}

// createLocalLifecycleAttachment writes a real local object under the test
// profile data directory and inserts the matching attachment row bound to the
// memo, mirroring a LOCAL storage attachment.
func createLocalLifecycleAttachment(ctx context.Context, t *testing.T, ts *TestService, ownerID int32, memoID *int32, uid, relativePath, content string) *store.Attachment {
	t.Helper()
	absolutePath := filepath.Join(ts.Profile.Data, filepath.FromSlash(relativePath))
	require.NoError(t, os.MkdirAll(filepath.Dir(absolutePath), 0o700))
	require.NoError(t, os.WriteFile(absolutePath, []byte(content), 0o600))
	attachment, err := ts.Store.CreateAttachment(ctx, &store.Attachment{
		UID:         uid,
		CreatorID:   ownerID,
		Filename:    filepath.Base(relativePath),
		Type:        "text/plain",
		Size:        int64(len(content)),
		StorageType: storepb.AttachmentStorageType_LOCAL,
		Reference:   filepath.ToSlash(relativePath),
		MemoID:      memoID,
	})
	require.NoError(t, err)
	return attachment
}

// TestMemoDeleteAttachmentCleanupLifecycle verifies the recoverable lifecycle
// end to end with fault-injected storage:
//   - unauthorized deletion is rejected at the permission gate and creates no
//     task and removes no file;
//   - a transient storage failure during DeleteMemo no longer fails the
//     committed deletion; a retryable task with the failure is persisted and
//     the residual file stays;
//   - a duplicate DeleteMemo gets the definite NotFound terminal;
//   - a fresh runner ("restart") drains the task and removes the residual file,
//     reaching the succeeded terminal state.
func TestMemoDeleteAttachmentCleanupLifecycle(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "cleanup-lifecycle-owner")
	require.NoError(t, err)
	stranger, err := ts.CreateRegularUser(ctx, "cleanup-lifecycle-stranger")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)
	strangerCtx := ts.CreateUserContext(ctx, stranger.ID)

	memo, err := ts.Store.CreateMemo(ctx, &store.Memo{
		UID:        "cleanup-lifecycle-memo",
		CreatorID:  owner.ID,
		Content:    "memo with an attachment",
		Visibility: store.Private,
	})
	require.NoError(t, err)

	const relativeRef = "cleanup-lifecycle/note.txt"
	filePath := filepath.Join(ts.Profile.Data, filepath.FromSlash(relativeRef))
	attachment := createLocalLifecycleAttachment(ctx, t, ts, owner.ID, &memo.ID,
		"cleanup-lifecycle-attachment", relativeRef, "attachment bytes")

	memoName := api.MemoNamePrefix + memo.UID

	// Permission: another signed-in user is denied before any deletion
	// transaction runs, so the memo, attachment, file and task queue all stay.
	_, err = ts.Service.DeleteMemo(strangerCtx, &apipb.DeleteMemoRequest{Name: memoName})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	stillMemo, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &memo.UID})
	require.NoError(t, err)
	require.NotNil(t, stillMemo)
	stillAttachment, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{ID: &attachment.ID})
	require.NoError(t, err)
	require.NotNil(t, stillAttachment)
	require.Empty(t, listCleanupTasksForAttachment(ctx, t, ts, attachment.UID))
	require.FileExists(t, filePath)

	// Fault injection: the storage delete fails transiently inside the request.
	failCtx := store.WithDeleteAttachmentStorageFailpoint(ownerCtx)
	_, err = ts.Service.DeleteMemo(failCtx, &apipb.DeleteMemoRequest{Name: memoName})
	require.NoError(t, err, "the memo deletion is committed and must not be reported as a redoable failure")

	// Database deletion is committed: memo and attachment rows are gone.
	deletedMemo, err := ts.Store.GetMemo(ctx, &store.FindMemo{UID: &memo.UID})
	require.NoError(t, err)
	require.Nil(t, deletedMemo)
	deletedAttachment, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{ID: &attachment.ID})
	require.NoError(t, err)
	require.Nil(t, deletedAttachment)

	// A retryable cleanup task survived with the captured descriptor and error.
	tasks := listCleanupTasksForAttachment(ctx, t, ts, attachment.UID)
	require.Len(t, tasks, 1)
	task := tasks[0]
	require.Equal(t, store.AttachmentCleanupSourceMemoDelete, task.Source)
	require.Equal(t, store.AttachmentCleanupStatusPending, task.Status)
	require.Equal(t, 1, task.Attempts)
	require.Contains(t, task.LastError, store.ErrDeleteAttachmentStorageFailpoint.Error())
	require.Equal(t, filepath.ToSlash(relativeRef), task.ObjectKey)
	require.Equal(t, filepath.ToSlash(relativeRef), task.Reference)
	require.FileExists(t, filePath, "the failed cleanup must leave the residual file for the retry round")

	// A duplicate request against the already-deleted memo has a clear terminal.
	_, err = ts.Service.DeleteMemo(ownerCtx, &apipb.DeleteMemoRequest{Name: memoName})
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Len(t, listCleanupTasksForAttachment(ctx, t, ts, attachment.UID), 1,
		"duplicate deletion must not create duplicate cleanup tasks")

	// Simulate a service restart: a new runner over the persisted queue runs a
	// round without the fault and finishes the cleanup.
	report := runCleanupRound(ctx, t, ts)
	require.Equal(t, 1, report.Claimed)
	require.Equal(t, 1, report.Succeeded)
	tasks = listCleanupTasksForAttachment(ctx, t, ts, attachment.UID)
	require.Len(t, tasks, 1)
	require.Equal(t, store.AttachmentCleanupStatusSucceeded, tasks[0].Status)
	require.NoFileExists(t, filePath, "the restarted cleanup round must remove the residual file")
}

// TestAttachmentCleanupReuseGuardRetainsReusedObject verifies the safety guard:
// when a later live attachment references the same object coordinates while a
// task is pending, the round marks the task skipped and never deletes the
// shared file. Deleting the new owner afterwards creates its own task that
// cleans the object.
func TestAttachmentCleanupReuseGuardRetainsReusedObject(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "cleanup-reuse-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)

	memo, err := ts.Store.CreateMemo(ctx, &store.Memo{
		UID: "cleanup-reuse-memo", CreatorID: owner.ID, Content: "reuse", Visibility: store.Private,
	})
	require.NoError(t, err)

	const relativeRef = "cleanup-reuse/shared.txt"
	filePath := filepath.Join(ts.Profile.Data, filepath.FromSlash(relativeRef))
	original := createLocalLifecycleAttachment(ctx, t, ts, owner.ID, &memo.ID,
		"cleanup-reuse-original", relativeRef, "shared bytes")

	failCtx := store.WithDeleteAttachmentStorageFailpoint(ownerCtx)
	_, err = ts.Service.DeleteMemo(failCtx, &apipb.DeleteMemoRequest{Name: api.MemoNamePrefix + memo.UID})
	require.NoError(t, err)
	require.Len(t, listCleanupTasksForAttachment(ctx, t, ts, original.UID), 1)
	require.FileExists(t, filePath)

	// A later attachment reuses the exact same stored object coordinates.
	reused, err := ts.Store.CreateAttachment(ctx, &store.Attachment{
		UID:         "cleanup-reuse-new-owner",
		CreatorID:   owner.ID,
		Filename:    "shared.txt",
		Type:        "text/plain",
		Size:        12,
		StorageType: storepb.AttachmentStorageType_LOCAL,
		Reference:   filepath.ToSlash(relativeRef),
	})
	require.NoError(t, err)

	report := runCleanupRound(ctx, t, ts)
	require.Equal(t, 1, report.Claimed)
	require.Equal(t, 1, report.Skipped)
	require.Equal(t, 0, report.Succeeded)

	oldTasks := listCleanupTasksForAttachment(ctx, t, ts, original.UID)
	require.Len(t, oldTasks, 1)
	require.Equal(t, store.AttachmentCleanupStatusSkipped, oldTasks[0].Status)
	require.FileExists(t, filePath, "the reused file must survive the guarded cleanup round")
	live, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &reused.UID})
	require.NoError(t, err)
	require.NotNil(t, live)

	// Deleting the new owner through the API enqueues its own task; the guard
	// now sees no live reference and the object is removed exactly once.
	_, err = ts.Service.DeleteAttachment(ownerCtx, &apipb.DeleteAttachmentRequest{
		Name: api.AttachmentNamePrefix + reused.UID,
	})
	require.NoError(t, err)
	require.NoFileExists(t, filePath)
	newTasks := listCleanupTasksForAttachment(ctx, t, ts, reused.UID)
	require.Len(t, newTasks, 1)
	require.Equal(t, store.AttachmentCleanupStatusSucceeded, newTasks[0].Status)
}

// scriptedCleanupDeleter is a fault-injecting ObjectDeleter. failFirst < 0
// fails every call (permanent outage); otherwise the first failFirst calls
// fail and later calls succeed (transient outage).
type scriptedCleanupDeleter struct {
	mu        sync.Mutex
	calls     int
	failFirst int
	err       error
}

func (d *scriptedCleanupDeleter) DeleteAttachmentObject(_ context.Context, _ *store.AttachmentCleanupTask) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	if d.failFirst < 0 || d.calls <= d.failFirst {
		if d.err != nil {
			return d.err
		}
		return errors.New("scripted storage fault")
	}
	return nil
}

// TestAttachmentCleanupDeadLetterIsTerminal verifies that a task whose
// storage keeps failing exhausts the retry budget into the terminal failed
// state, is processed exactly MaxAttempts times, and is never claimed again.
func TestAttachmentCleanupDeadLetterIsTerminal(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "cleanup-deadletter-owner")
	require.NoError(t, err)
	ownerCtx := ts.CreateUserContext(ctx, owner.ID)

	memo, err := ts.Store.CreateMemo(ctx, &store.Memo{
		UID: "cleanup-deadletter-memo", CreatorID: owner.ID, Content: "dead letter", Visibility: store.Private,
	})
	require.NoError(t, err)
	const relativeRef = "cleanup-deadletter/stuck.txt"
	filePath := filepath.Join(ts.Profile.Data, filepath.FromSlash(relativeRef))
	attachment := createLocalLifecycleAttachment(ctx, t, ts, owner.ID, &memo.ID,
		"cleanup-deadletter-attachment", relativeRef, "stuck bytes")

	deleter := &scriptedCleanupDeleter{failFirst: -1, err: errors.New("permanent storage failure")}
	policy := cleanupLifecyclePolicy()
	policy.MaxAttempts = 3
	policy.Deleter = deleter
	runner := attachmentcleanup.NewRunner(ts.Store, policy)
	ts.Service.AttachmentCleanup = runner

	// The request-path round performs attempt 1 and never fails the request.
	_, err = ts.Service.DeleteMemo(ownerCtx, &apipb.DeleteMemoRequest{Name: api.MemoNamePrefix + memo.UID})
	require.NoError(t, err)
	require.Equal(t, 1, deleter.calls)

	// Two more restart-style rounds exhaust the budget.
	_, err = runner.RunOnce(ctx)
	require.NoError(t, err)
	_, err = runner.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, deleter.calls)

	tasks := listCleanupTasksForAttachment(ctx, t, ts, attachment.UID)
	require.Len(t, tasks, 1)
	require.Equal(t, store.AttachmentCleanupStatusFailed, tasks[0].Status)
	require.Equal(t, 3, tasks[0].Attempts)
	require.Contains(t, tasks[0].LastError, "permanent storage failure")
	require.FileExists(t, filePath, "a dead-lettered object is left for operator intervention")

	// Terminal tasks are not claimed by further rounds.
	report, err := runner.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, report.Claimed)
	require.Equal(t, 3, deleter.calls, "the terminal task must not be retried")
}

// TestAttachmentCleanupReclaimsExpiredProcessingClaim simulates a worker crash
// after claiming a task: the row stays processing with an aged lease, and a
// later runner reclaims and completes it.
func TestAttachmentCleanupReclaimsExpiredProcessingClaim(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()

	owner, err := ts.CreateRegularUser(ctx, "cleanup-stale-owner")
	require.NoError(t, err)

	const relativeRef = "cleanup-stale/after-crash.txt"
	filePath := filepath.Join(ts.Profile.Data, filepath.FromSlash(relativeRef))
	attachment := createLocalLifecycleAttachment(ctx, t, ts, owner.ID, nil,
		"cleanup-stale-attachment", relativeRef, "crash recovery bytes")

	tasks := store.AttachmentCleanupTasksFromAttachments([]*store.Attachment{attachment}, store.AttachmentCleanupSourceAttachmentDelete)
	require.Len(t, tasks, 1)
	require.NoError(t, ts.Store.EnqueueAttachmentCleanupTasks(ctx, tasks))
	taskUID := tasks[0].UID

	// The deletion transaction has committed the attachment row away; remove
	// the row directly (the object file remains for the recovery round).
	_, err = ts.Store.GetDriver().GetDB().ExecContext(ctx, "DELETE FROM attachment WHERE id = ?", attachment.ID)
	require.NoError(t, err)

	// A worker claims the task, then crashes before recording an outcome.
	claimed, err := ts.Store.ClaimDueAttachmentCleanupTasks(ctx, time.Now().Unix(), time.Now().Unix()-60, 10)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Equal(t, taskUID, claimed[0].UID)

	// Age the lease far beyond the runner's lease timeout.
	_, err = ts.Store.GetDriver().GetDB().ExecContext(ctx,
		"UPDATE attachment_cleanup_task SET status = ?, claimed_at = ? WHERE uid = ?",
		store.AttachmentCleanupStatusProcessing, time.Now().Add(-10*time.Minute).Unix(), taskUID)
	require.NoError(t, err)

	policy := cleanupLifecyclePolicy()
	policy.LeaseTimeout = time.Minute
	report := runCleanupRound(ctx, t, ts, policy)
	require.Equal(t, 1, report.Claimed)
	require.Equal(t, 1, report.Succeeded)

	stored, err := ts.Store.ListAttachmentCleanupTasks(ctx, &store.FindAttachmentCleanupTask{UID: &taskUID})
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Equal(t, store.AttachmentCleanupStatusSucceeded, stored[0].Status)
	require.NoFileExists(t, filePath)
}

// TestMemoDeleteS3AttachmentCleanupAcrossRestart exercises the queue against a
// fault-injected storage deletion hook with a real in-process S3 fake: the
// first round fails at the storage boundary and keeps the object; a restart
// round resolves the persisted S3 storage and deletes the object.
func TestMemoDeleteS3AttachmentCleanupAcrossRestart(t *testing.T) {
	ctx := context.Background()
	ts := NewTestService(t)
	defer ts.Cleanup()
	fake := fakes3.New(t, "cleanup-s3-bucket")

	user, err := ts.CreateRegularUser(ctx, "cleanup-s3-owner")
	require.NoError(t, err)
	userCtx := ts.CreateUserContext(ctx, user.ID)
	storage := fakeStorage("cleanup-s3", "Cleanup S3", fake.Config("cleanup-s3-bucket"))
	upsertS3StorageSetting(ctx, t, ts, storage.Id, storage)

	memo, err := ts.Service.CreateMemo(userCtx, &apipb.CreateMemoRequest{
		Memo: &apipb.Memo{Content: "s3 cleanup memo", Visibility: apipb.Visibility_PRIVATE},
	})
	require.NoError(t, err)
	created, err := ts.Service.CreateAttachment(userCtx, &apipb.CreateAttachmentRequest{
		Attachment: &apipb.Attachment{
			Filename: "cleanup-object.txt",
			Type:     "text/plain",
			Content:  []byte("s3 object bytes"),
			Memo:     &memo.Name,
		},
	})
	require.NoError(t, err)
	attachmentUID, err := api.ExtractAttachmentUIDFromName(created.Name)
	require.NoError(t, err)
	storedAttachment, err := ts.Store.GetAttachment(ctx, &store.FindAttachment{UID: &attachmentUID})
	require.NoError(t, err)
	require.Equal(t, storepb.AttachmentStorageType_S3, storedAttachment.StorageType)
	s3Object := storedAttachment.Payload.GetS3Object()
	require.NotEmpty(t, s3Object.GetKey())
	objectContent, err := fake.GetObject("cleanup-s3-bucket", s3Object.GetKey())
	require.NoError(t, err)
	require.Equal(t, "s3 object bytes", string(objectContent))

	// Fault-injected storage deletion during memo removal.
	failCtx := store.WithDeleteAttachmentStorageFailpoint(userCtx)
	_, err = ts.Service.DeleteMemo(failCtx, &apipb.DeleteMemoRequest{Name: memo.Name})
	require.NoError(t, err)

	tasks := listCleanupTasksForAttachment(ctx, t, ts, attachmentUID)
	require.Len(t, tasks, 1)
	require.Equal(t, store.AttachmentCleanupStatusPending, tasks[0].Status)
	require.Equal(t, s3Object.GetKey(), tasks[0].ObjectKey)
	_, err = fake.GetObject("cleanup-s3-bucket", s3Object.GetKey())
	require.NoError(t, err, "the S3 object must survive the failed round")

	// Restart round without the fault resolves the registered storage and
	// deletes the object.
	report := runCleanupRound(ctx, t, ts)
	require.Equal(t, 1, report.Succeeded)
	tasks = listCleanupTasksForAttachment(ctx, t, ts, attachmentUID)
	require.Len(t, tasks, 1)
	require.Equal(t, store.AttachmentCleanupStatusSucceeded, tasks[0].Status)
	_, err = fake.GetObject("cleanup-s3-bucket", s3Object.GetKey())
	require.Error(t, err, "the restarted cleanup round must delete the S3 object")
}

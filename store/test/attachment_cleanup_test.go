package test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/store"
)

func cleanupTestAttachment(uid, reference string, storageType storepb.AttachmentStorageType) *store.Attachment {
	return &store.Attachment{
		UID:         uid,
		CreatorID:   1,
		Filename:    "file.bin",
		Type:        "application/octet-stream",
		Size:        4,
		StorageType: storageType,
		Reference:   reference,
		Payload:     &storepb.AttachmentPayload{},
	}
}

// TestAttachmentCleanupTaskEnqueueIsIdempotent verifies the unique
// attachment_uid key collapses repeated enqueues (atomic deletion tx plus the
// post-commit helper can both enqueue the same snapshot).
func TestAttachmentCleanupTaskEnqueueIsIdempotent(t *testing.T) {
	ctx := context.Background()
	ts := NewTestingStore(ctx, t)
	defer ts.Close()

	attachment := cleanupTestAttachment("cleanup-queue-idempotent", "assets/idempotent.bin", storepb.AttachmentStorageType_LOCAL)
	first := store.AttachmentCleanupTasksFromAttachments([]*store.Attachment{attachment}, store.AttachmentCleanupSourceMemoDelete)
	require.Len(t, first, 1)
	require.NoError(t, ts.EnqueueAttachmentCleanupTasks(ctx, first))

	// A second enqueue builds fresh task UIDs but the same attachment UID.
	second := store.AttachmentCleanupTasksFromAttachments([]*store.Attachment{attachment}, store.AttachmentCleanupSourceMemoDelete)
	require.Len(t, second, 1)
	require.NotEqual(t, first[0].UID, second[0].UID)
	require.NoError(t, ts.EnqueueAttachmentCleanupTasks(ctx, second))

	tasks, err := ts.ListAttachmentCleanupTasks(ctx, &store.FindAttachmentCleanupTask{AttachmentUID: &attachment.UID})
	require.NoError(t, err)
	require.Len(t, tasks, 1, "the unique attachment_uid must keep one task")
	require.Equal(t, store.AttachmentCleanupStatusPending, tasks[0].Status)
}

// TestAttachmentCleanupTaskClaimAndTransition exercises the due claim, the
// processing lease and terminal updates through the store facade.
func TestAttachmentCleanupTaskClaimAndTransition(t *testing.T) {
	ctx := context.Background()
	ts := NewTestingStore(ctx, t)
	defer ts.Close()

	attachment := cleanupTestAttachment("cleanup-queue-claim", "assets/claim.bin", storepb.AttachmentStorageType_LOCAL)
	tasks := store.AttachmentCleanupTasksFromAttachments([]*store.Attachment{attachment}, store.AttachmentCleanupSourceAttachmentDelete)
	require.NoError(t, ts.EnqueueAttachmentCleanupTasks(ctx, tasks))
	taskUID := tasks[0].UID

	now := time.Now().Unix()
	claimed, err := ts.ClaimDueAttachmentCleanupTasks(ctx, now, now-300, 10)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Equal(t, taskUID, claimed[0].UID)
	require.Equal(t, store.AttachmentCleanupStatusProcessing, claimed[0].Status)
	require.Equal(t, now, claimed[0].ClaimedAt)

	// A second claim round must not hand out the fresh lease.
	again, err := ts.ClaimDueAttachmentCleanupTasks(ctx, now+1, now-300, 10)
	require.NoError(t, err)
	require.Empty(t, again)

	// Record a retryable failure with backoff.
	claimed[0].Attempts = 1
	claimed[0].Status = store.AttachmentCleanupStatusPending
	claimed[0].LastError = "temporary storage outage"
	claimed[0].NextRetryTs = now + 60
	require.NoError(t, ts.UpdateAttachmentCleanupTask(ctx, claimed[0]))

	// Not due yet: the future next_retry_ts blocks the claim.
	due, err := ts.ClaimDueAttachmentCleanupTasks(ctx, now+30, now-300, 10)
	require.NoError(t, err)
	require.Empty(t, due)

	// Due again once the backoff elapses.
	due, err = ts.ClaimDueAttachmentCleanupTasks(ctx, now+61, now-300, 10)
	require.NoError(t, err)
	require.Len(t, due, 1)
	require.Equal(t, store.AttachmentCleanupStatusProcessing, due[0].Status)

	// Terminal success is never claimed.
	due[0].Status = store.AttachmentCleanupStatusSucceeded
	due[0].LastError = ""
	due[0].NextRetryTs = 0
	require.NoError(t, ts.UpdateAttachmentCleanupTask(ctx, due[0]))
	terminal, err := ts.ClaimDueAttachmentCleanupTasks(ctx, now+100000, now-300, 10)
	require.NoError(t, err)
	require.Empty(t, terminal)

	stored, err := ts.ListAttachmentCleanupTasks(ctx, &store.FindAttachmentCleanupTask{UID: &taskUID})
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Equal(t, store.AttachmentCleanupStatusSucceeded, stored[0].Status)
}

// TestAttachmentCleanupTaskReclaimsStaleLease verifies a processing claim
// older than the lease threshold is reclaimed after a worker crash.
func TestAttachmentCleanupTaskReclaimsStaleLease(t *testing.T) {
	ctx := context.Background()
	ts := NewTestingStore(ctx, t)
	defer ts.Close()

	attachment := cleanupTestAttachment("cleanup-queue-stale", "assets/stale.bin", storepb.AttachmentStorageType_S3)
	attachment.Payload = &storepb.AttachmentPayload{
		Payload: &storepb.AttachmentPayload_S3Object_{
			S3Object: &storepb.AttachmentPayload_S3Object{Key: "stale-key", StorageId: "s3-storage"},
		},
	}
	tasks := store.AttachmentCleanupTasksFromAttachments([]*store.Attachment{attachment}, store.AttachmentCleanupSourceUserDelete)
	require.NoError(t, ts.EnqueueAttachmentCleanupTasks(ctx, tasks))

	now := time.Now().Unix()
	claimed, err := ts.ClaimDueAttachmentCleanupTasks(ctx, now, now-60, 10)
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	// Age the lease directly, as if the worker died without updating.
	_, err = ts.GetDriver().GetDB().ExecContext(ctx,
		"UPDATE attachment_cleanup_task SET claimed_at = ? WHERE id = ?", now-600, claimed[0].ID)
	require.NoError(t, err)

	reclaimed, err := ts.ClaimDueAttachmentCleanupTasks(ctx, now+1, now-60, 10)
	require.NoError(t, err)
	require.Len(t, reclaimed, 1, "an expired processing lease must be reclaimable")
	require.Equal(t, store.AttachmentCleanupStatusProcessing, reclaimed[0].Status)
}

// TestAttachmentCleanupObjectInUseGuard checks the reuse safety comparison
// against live attachment metadata.
func TestAttachmentCleanupObjectInUseGuard(t *testing.T) {
	ctx := context.Background()
	ts := NewTestingStore(ctx, t)
	defer ts.Close()

	owner, err := ts.CreateUser(ctx, &store.User{Username: "cleanup-guard-owner", Role: store.RoleUser, PasswordHash: "hash"})
	require.NoError(t, err)

	live, err := ts.CreateAttachment(ctx, &store.Attachment{
		UID: "cleanup-guard-live", CreatorID: owner.ID, Filename: "reused.txt", Type: "text/plain",
		StorageType: storepb.AttachmentStorageType_LOCAL, Reference: "assets/reused.txt",
	})
	require.NoError(t, err)
	require.NotNil(t, live)

	task := store.NewAttachmentCleanupTask(&store.Attachment{
		UID: "cleanup-guard-deleted", StorageType: storepb.AttachmentStorageType_LOCAL,
		Reference: "assets/reused.txt",
	}, store.AttachmentCleanupSourceMemoDelete, time.Now())
	require.NotNil(t, task)
	inUse, err := ts.AttachmentCleanupObjectInUse(ctx, task)
	require.NoError(t, err)
	require.True(t, inUse, "the same local reference held by a live attachment is in use")

	other := store.NewAttachmentCleanupTask(&store.Attachment{
		UID: "cleanup-guard-other", StorageType: storepb.AttachmentStorageType_LOCAL,
		Reference: "assets/never-reused.txt",
	}, store.AttachmentCleanupSourceMemoDelete, time.Now())
	inUse, err = ts.AttachmentCleanupObjectInUse(ctx, other)
	require.NoError(t, err)
	require.False(t, inUse)

	// S3 coordinates match on key plus storage id.
	s3Task := store.NewAttachmentCleanupTask(&store.Attachment{
		UID: "cleanup-guard-s3", StorageType: storepb.AttachmentStorageType_S3,
		Payload: &storepb.AttachmentPayload{Payload: &storepb.AttachmentPayload_S3Object_{
			S3Object: &storepb.AttachmentPayload_S3Object{Key: "shared-key", StorageId: "s3-1"},
		}},
	}, store.AttachmentCleanupSourceMemoDelete, time.Now())
	require.NotNil(t, s3Task)
	s3Live, err := ts.CreateAttachment(ctx, &store.Attachment{
		UID: "cleanup-guard-s3-live", CreatorID: owner.ID, Filename: "s3.txt", Type: "text/plain",
		StorageType: storepb.AttachmentStorageType_S3,
		Payload: &storepb.AttachmentPayload{Payload: &storepb.AttachmentPayload_S3Object_{
			S3Object: &storepb.AttachmentPayload_S3Object{Key: "shared-key", StorageId: "s3-1"},
		}},
	})
	require.NoError(t, err)
	require.NotNil(t, s3Live)
	inUse, err = ts.AttachmentCleanupObjectInUse(ctx, s3Task)
	require.NoError(t, err)
	require.True(t, inUse)

	// Same key in a different storage namespace is not the same object.
	s3OtherNamespace := store.NewAttachmentCleanupTask(&store.Attachment{
		UID: "cleanup-guard-s3-other", StorageType: storepb.AttachmentStorageType_S3,
		Payload: &storepb.AttachmentPayload{Payload: &storepb.AttachmentPayload_S3Object_{
			S3Object: &storepb.AttachmentPayload_S3Object{Key: "shared-key", StorageId: "s3-2"},
		}},
	}, store.AttachmentCleanupSourceMemoDelete, time.Now())
	inUse, err = ts.AttachmentCleanupObjectInUse(ctx, s3OtherNamespace)
	require.NoError(t, err)
	require.False(t, inUse)
}

// TestAttachmentCleanupTaskCoversAllAttachmentTypes verifies every deleted
// attachment gets a task: managed objects are deleted, while database-blob
// and external-link tasks still drive derived-cache cleanup. The reuse ref
// scan itself only reports LOCAL/S3 live attachments.
func TestAttachmentCleanupTaskCoversAllAttachmentTypes(t *testing.T) {
	ctx := context.Background()
	ts := NewTestingStore(ctx, t)
	defer ts.Close()

	blobAttachment := cleanupTestAttachment("cleanup-unmanaged-blob", "", storepb.AttachmentStorageType_ATTACHMENT_STORAGE_TYPE_UNSPECIFIED)
	blobAttachment.Blob = []byte("bytes")
	external := cleanupTestAttachment("cleanup-unmanaged-external", "https://example.com/file", storepb.AttachmentStorageType_EXTERNAL)
	managed := cleanupTestAttachment("cleanup-managed-local", "assets/x.bin", storepb.AttachmentStorageType_LOCAL)
	tasks := store.AttachmentCleanupTasksFromAttachments([]*store.Attachment{blobAttachment, external, managed}, store.AttachmentCleanupSourceMemoDelete)
	require.Len(t, tasks, 3)
	require.NoError(t, ts.EnqueueAttachmentCleanupTasks(ctx, tasks))

	all, err := ts.ListAttachmentCleanupTasks(ctx, &store.FindAttachmentCleanupTask{})
	require.NoError(t, err)
	require.Len(t, all, 3)

	refs, err := ts.GetDriver().ListAttachmentStorageObjectRefs(ctx)
	require.NoError(t, err)
	for _, ref := range refs {
		require.Contains(t, []storepb.AttachmentStorageType{
			storepb.AttachmentStorageType_LOCAL,
			storepb.AttachmentStorageType_S3,
		}, ref.StorageType)
	}
}

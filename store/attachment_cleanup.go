package store

import (
	"context"
	"time"

	"github.com/pkg/errors"

	"github.com/usememos/memos/internal/random"
	storepb "github.com/usememos/memos/proto/gen/store"
)

// Attachment cleanup task lifecycle states. The state machine is owned by
// core/attachmentcleanup; the store only persists and claims rows.
const (
	// AttachmentCleanupStatusPending is waiting for a worker round. A task
	// becomes due when next_retry_ts is in the past.
	AttachmentCleanupStatusPending = "pending"
	// AttachmentCleanupStatusProcessing is claimed by a worker with a lease
	// (claimed_at). A claim older than the lease is reclaimable after a crash.
	AttachmentCleanupStatusProcessing = "processing"
	// AttachmentCleanupStatusSucceeded is the terminal state after the object
	// was deleted (or was already absent, which storage deletes treat as success).
	AttachmentCleanupStatusSucceeded = "succeeded"
	// AttachmentCleanupStatusSkipped is terminal: the object coordinates are
	// referenced by a live attachment again, so deleting it would remove a
	// file later reused.
	AttachmentCleanupStatusSkipped = "skipped"
	// AttachmentCleanupStatusFailed is the terminal dead-letter state after
	// the retry budget is exhausted. The last error stays recorded for
	// operator intervention.
	AttachmentCleanupStatusFailed = "failed"
)

// Attachment cleanup task sources identify the deletion lifecycle that
// produced the task. They are diagnostics only; every source shares the same
// retry and safety rules.
const (
	AttachmentCleanupSourceMemoDelete        = "memo_delete"
	AttachmentCleanupSourceSpaceDelete       = "space_delete"
	AttachmentCleanupSourceUserDelete        = "user_delete"
	AttachmentCleanupSourceAttachmentDelete  = "attachment_delete"
	AttachmentCleanupSourceMemoUpdate        = "memo_update"
	AttachmentCleanupSourceAttachmentReplace = "attachment_replace"
)

// AttachmentCleanupTask is a durable, retryable request to remove one managed
// attachment storage object after its attachment row was deleted. The
// descriptor is a snapshot of the deleted row's storage coordinates, so the
// task never depends on the attachment row still existing.
type AttachmentCleanupTask struct {
	ID int32
	// UID is the task's own stable identifier.
	UID string
	// AttachmentUID is the deleted attachment's UID. It is the idempotency
	// key: an attachment row is deleted exactly once, so at most one task per
	// attachment UID exists.
	AttachmentUID string
	// AttachmentID is the deleted attachment row's system ID, captured for
	// diagnostics and derived-cache naming.
	AttachmentID int32
	// MemoID is the binding the deleted attachment had, when known.
	MemoID *int32
	// Source is the deletion lifecycle that enqueued the task.
	Source string

	// Storage coordinates captured from the deleted attachment.
	StorageType storepb.AttachmentStorageType
	// Reference is the LOCAL relative (or absolute) file path.
	Reference string
	// ObjectKey is the physical object identity used by the reuse guard:
	// the LOCAL reference or the S3 object key.
	ObjectKey string
	// StorageID is the S3 storage registry id ("" for LOCAL and legacy
	// embedded-config S3 objects).
	StorageID string
	// Payload carries the S3 object key, storage id and any legacy embedded
	// configuration.
	Payload *storepb.AttachmentPayload

	Status      string
	Attempts    int
	LastError   string
	NextRetryTs int64
	ClaimedAt   int64
	CreatedTs   int64
	UpdatedTs   int64
}

// FindAttachmentCleanupTask filters cleanup task rows.
type FindAttachmentCleanupTask struct {
	ID            *int32
	IDList        []int32
	UID           *string
	AttachmentUID *string
	Status        *string
	Limit         *int
}

// AttachmentStorageObjectRef is a metadata-only descriptor of a live managed
// attachment, used by the reuse guard. Blob bytes are never loaded.
type AttachmentStorageObjectRef struct {
	ID          int32
	UID         string
	StorageType storepb.AttachmentStorageType
	Reference   string
	Payload     *storepb.AttachmentPayload
}

// ToAttachment reconstructs the descriptor the storage deletion path and the
// object-identity comparison consume.
func (r *AttachmentStorageObjectRef) ToAttachment() *Attachment {
	if r == nil {
		return nil
	}
	return &Attachment{
		ID:          r.ID,
		UID:         r.UID,
		StorageType: r.StorageType,
		Reference:   r.Reference,
		Payload:     r.Payload,
	}
}

// NewAttachmentCleanupTask builds a retryable cleanup task for a deleted
// attachment. Every deleted attachment gets a task: LOCAL/S3 objects are
// deleted, while database-blob (UNSPECIFIED) and EXTERNAL attachments have
// no managed object to remove but still need their derived cache files
// (thumbnails, motion clips) swept, which the shared storage deletion path
// performs for every storage type. It returns nil only for a nil attachment
// or one without a UID.
func NewAttachmentCleanupTask(attachment *Attachment, source string, now time.Time) *AttachmentCleanupTask {
	if attachment == nil || attachment.UID == "" {
		return nil
	}
	nowTs := now.Unix()
	task := &AttachmentCleanupTask{
		UID:           random.UUID(),
		AttachmentUID: attachment.UID,
		AttachmentID:  attachment.ID,
		MemoID:        attachment.MemoID,
		Source:        source,
		StorageType:   attachment.StorageType,
		Reference:     attachment.Reference,
		Payload:       attachment.Payload,
		Status:        AttachmentCleanupStatusPending,
		NextRetryTs:   0,
		CreatedTs:     nowTs,
		UpdatedTs:     nowTs,
	}
	switch attachment.StorageType {
	case storepb.AttachmentStorageType_LOCAL:
		task.ObjectKey = attachment.Reference
	case storepb.AttachmentStorageType_S3:
		object := attachment.Payload.GetS3Object()
		task.ObjectKey = object.GetKey()
		task.StorageID = object.GetStorageId()
	default:
		// UNSPECIFIED (database blob) and EXTERNAL links carry no managed
		// object coordinates; the worker still sweeps derived caches.
	}
	return task
}

// AttachmentCleanupTasksFromAttachments builds one task per managed storage
// attachment in deletion order.
func AttachmentCleanupTasksFromAttachments(attachments []*Attachment, source string) []*AttachmentCleanupTask {
	now := time.Now()
	tasks := make([]*AttachmentCleanupTask, 0, len(attachments))
	for _, attachment := range attachments {
		if task := NewAttachmentCleanupTask(attachment, source, now); task != nil {
			tasks = append(tasks, task)
		}
	}
	return tasks
}

// ToAttachment reconstructs the storage descriptor the existing attachment
// storage deletion path consumes. The task snapshot is authoritative because
// the original attachment row is gone; the attachment UID keeps derived-cache
// naming aligned with the deleted row.
func (t *AttachmentCleanupTask) ToAttachment() *Attachment {
	if t == nil {
		return nil
	}
	return &Attachment{
		ID:          t.AttachmentID,
		UID:         t.AttachmentUID,
		StorageType: t.StorageType,
		Reference:   t.Reference,
		Payload:     t.Payload,
	}
}

// SameManagedStorageObject reports whether two attachment descriptors address
// the same physical managed object. LOCAL objects compare their stored
// reference; S3 objects compare key and storage registry id (a legacy
// embedded-config object has an empty storage id and matches on key alone,
// matching ResolveStorage's fallback chain).
func SameManagedStorageObject(left, right *Attachment) bool {
	if left == nil || right == nil || left.StorageType != right.StorageType {
		return false
	}
	switch left.StorageType {
	case storepb.AttachmentStorageType_LOCAL:
		return left.Reference != "" && left.Reference == right.Reference
	case storepb.AttachmentStorageType_S3:
		leftObject := left.Payload.GetS3Object()
		rightObject := right.Payload.GetS3Object()
		if leftObject == nil || rightObject == nil {
			return false
		}
		if leftObject.Key == "" || leftObject.Key != rightObject.Key {
			return false
		}
		return leftObject.StorageId == rightObject.StorageId
	default:
		return false
	}
}

// EnqueueAttachmentCleanupTasks persists cleanup tasks idempotently. Rows
// whose attachment UID already has a task are skipped, so a deletion path
// that enqueues atomically in its transaction and the post-commit helper can
// both call this without duplicating work.
func (s *Store) EnqueueAttachmentCleanupTasks(ctx context.Context, tasks []*AttachmentCleanupTask) error {
	if len(tasks) == 0 {
		return nil
	}
	for _, task := range tasks {
		if task == nil || task.AttachmentUID == "" {
			return errors.New("attachment cleanup task requires an attachment UID")
		}
		if task.Status == "" {
			task.Status = AttachmentCleanupStatusPending
		}
	}
	return s.driver.InsertAttachmentCleanupTasks(ctx, tasks)
}

// ListAttachmentCleanupTasks returns cleanup tasks matching find.
func (s *Store) ListAttachmentCleanupTasks(ctx context.Context, find *FindAttachmentCleanupTask) ([]*AttachmentCleanupTask, error) {
	return s.driver.ListAttachmentCleanupTasks(ctx, find)
}

// ClaimDueAttachmentCleanupTasks atomically claims the next due tasks.
// nowTs is the current unix time; staleBeforeTs marks processing claims
// older than the lease as reclaimable.
func (s *Store) ClaimDueAttachmentCleanupTasks(ctx context.Context, nowTs, staleBeforeTs int64, limit int) ([]*AttachmentCleanupTask, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.driver.ClaimDueAttachmentCleanupTasks(ctx, nowTs, staleBeforeTs, limit)
}

// UpdateAttachmentCleanupTask persists a task's state transition.
func (s *Store) UpdateAttachmentCleanupTask(ctx context.Context, task *AttachmentCleanupTask) error {
	if task == nil || task.ID <= 0 {
		return errors.New("attachment cleanup task requires an ID")
	}
	task.UpdatedTs = time.Now().Unix()
	return s.driver.UpdateAttachmentCleanupTask(ctx, task)
}

// AttachmentCleanupObjectInUse is the reuse safety guard: it asks whether a
// live attachment row now references the exact storage object captured by the
// task. The comparison runs in Go over metadata-only refs, so it behaves
// identically on SQLite, MySQL/MariaDB and PostgreSQL without dialect JSON
// queries. The worker checks this immediately before deleting so a file
// reused by a later attachment is never removed.
func (s *Store) AttachmentCleanupObjectInUse(ctx context.Context, task *AttachmentCleanupTask) (bool, error) {
	if task == nil {
		return false, nil
	}
	refs, err := s.driver.ListAttachmentStorageObjectRefs(ctx)
	if err != nil {
		return false, errors.Wrap(err, "failed to list live attachment storage refs")
	}
	target := task.ToAttachment()
	for _, ref := range refs {
		if SameManagedStorageObject(target, ref.ToAttachment()) {
			return true, nil
		}
	}
	return false, nil
}

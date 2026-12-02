package mysql

import (
	"context"
	"database/sql"
	"strings"

	"github.com/pkg/errors"
	"google.golang.org/protobuf/encoding/protojson"

	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/store"
)

// cleanupTaskExecer is the common ExecContext surface of *sql.DB and *sql.Tx.
type cleanupTaskExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// insertMySQLAttachmentCleanupTasks writes cleanup tasks inside a deletion
// transaction (or on the store handle). The unique attachment_uid makes the
// insert idempotent against a post-commit enqueue of the same snapshots.
func insertMySQLAttachmentCleanupTasks(ctx context.Context, executor cleanupTaskExecer, tasks []*store.AttachmentCleanupTask) error {
	for _, task := range tasks {
		if task == nil {
			continue
		}
		payloadString := "{}"
		if task.Payload != nil {
			bytes, err := protojson.Marshal(task.Payload)
			if err != nil {
				return errors.Wrap(err, "failed to marshal cleanup task payload")
			}
			payloadString = string(bytes)
		}
		_, err := executor.ExecContext(ctx, `INSERT INTO attachment_cleanup_task
			(uid, attachment_uid, attachment_id, memo_id, source, storage_type, reference,
			 object_key, storage_id, payload, status, attempts, last_error,
			 next_retry_ts, claimed_at, created_ts, updated_ts)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE id = id`,
			task.UID, task.AttachmentUID, task.AttachmentID, task.MemoID, task.Source,
			attachmentStorageTypeString(task.StorageType), task.Reference,
			task.ObjectKey, task.StorageID, payloadString,
			task.Status, task.Attempts, task.LastError,
			task.NextRetryTs, task.ClaimedAt, task.CreatedTs, task.UpdatedTs,
		)
		if err != nil {
			return errors.Wrap(err, "failed to insert attachment cleanup task")
		}
	}
	return nil
}

func (d *DB) InsertAttachmentCleanupTasks(ctx context.Context, tasks []*store.AttachmentCleanupTask) error {
	return insertMySQLAttachmentCleanupTasks(ctx, d.db, tasks)
}

const mysqlCleanupTaskColumns = `id, uid, attachment_uid, attachment_id, memo_id, source,
	storage_type, reference, object_key, storage_id, payload, status, attempts, last_error,
	next_retry_ts, claimed_at, created_ts, updated_ts`

func (d *DB) ListAttachmentCleanupTasks(ctx context.Context, find *store.FindAttachmentCleanupTask) ([]*store.AttachmentCleanupTask, error) {
	where, args := []string{"1 = 1"}, []any{}
	if find != nil {
		if v := find.ID; v != nil {
			where = append(where, "id = ?")
			args = append(args, *v)
		}
		if len(find.IDList) > 0 {
			clause, listArgs := deleteUserInClause(1, find.IDList)
			where = append(where, "id IN "+clause)
			args = append(args, listArgs...)
		}
		if v := find.UID; v != nil {
			where = append(where, "uid = ?")
			args = append(args, *v)
		}
		if v := find.AttachmentUID; v != nil {
			where = append(where, "attachment_uid = ?")
			args = append(args, *v)
		}
		if v := find.Status; v != nil {
			where = append(where, "status = ?")
			args = append(args, *v)
		}
	}

	query := `SELECT ` + mysqlCleanupTaskColumns + `
		FROM attachment_cleanup_task WHERE ` + strings.Join(where, " AND ") + ` ORDER BY id ASC`
	if find != nil && find.Limit != nil {
		query += " LIMIT ?"
		args = append(args, *find.Limit)
	}

	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list attachment cleanup tasks")
	}
	defer rows.Close()

	tasks := make([]*store.AttachmentCleanupTask, 0)
	for rows.Next() {
		task, err := scanMySQLAttachmentCleanupTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, errors.Wrap(rows.Err(), "failed to read attachment cleanup tasks")
}

func scanMySQLAttachmentCleanupTask(scanner interface {
	Scan(dest ...any) error
}) (*store.AttachmentCleanupTask, error) {
	task := &store.AttachmentCleanupTask{}
	var memoID sql.NullInt32
	var storageType string
	var payloadBytes []byte
	if err := scanner.Scan(
		&task.ID, &task.UID, &task.AttachmentUID, &task.AttachmentID, &memoID, &task.Source,
		&storageType, &task.Reference, &task.ObjectKey, &task.StorageID, &payloadBytes,
		&task.Status, &task.Attempts, &task.LastError, &task.NextRetryTs,
		&task.ClaimedAt, &task.CreatedTs, &task.UpdatedTs,
	); err != nil {
		return nil, errors.Wrap(err, "failed to scan attachment cleanup task")
	}
	if memoID.Valid {
		task.MemoID = &memoID.Int32
	}
	task.StorageType = storepb.AttachmentStorageType(storepb.AttachmentStorageType_value[storageType])
	payload := &storepb.AttachmentPayload{}
	if len(payloadBytes) > 0 {
		if err := protojsonUnmarshaler.Unmarshal(payloadBytes, payload); err != nil {
			return nil, errors.Wrap(err, "failed to unmarshal cleanup task payload")
		}
	}
	task.Payload = payload
	return task, nil
}

func (d *DB) ClaimDueAttachmentCleanupTasks(ctx context.Context, nowTs, staleBeforeTs int64, limit int) ([]*store.AttachmentCleanupTask, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, errors.Wrap(err, "failed to begin cleanup claim transaction")
	}
	defer func() { _ = tx.Rollback() }()

	claimedIDs, err := listMySQLDueCleanupTaskIDs(ctx, tx, nowTs, staleBeforeTs, limit)
	if err != nil {
		return nil, err
	}

	for _, id := range claimedIDs {
		result, err := tx.ExecContext(ctx, `UPDATE attachment_cleanup_task
			SET status = ?, claimed_at = ?, updated_ts = ?
			WHERE id = ? AND (
				(status = ? AND next_retry_ts <= ?) OR
				(status = ? AND claimed_at < ?)
			)`,
			store.AttachmentCleanupStatusProcessing, nowTs, nowTs, id,
			store.AttachmentCleanupStatusPending, nowTs,
			store.AttachmentCleanupStatusProcessing, staleBeforeTs,
		)
		if err != nil {
			return nil, errors.Wrap(err, "failed to claim cleanup task")
		}
		if affected, err := result.RowsAffected(); err != nil {
			return nil, errors.Wrap(err, "failed to count claimed cleanup task")
		} else if affected != 1 {
			claimedIDs = removeMySQLCleanupTaskID(claimedIDs, id)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, errors.Wrap(err, "failed to commit cleanup claim")
	}
	if len(claimedIDs) == 0 {
		return nil, nil
	}
	return d.ListAttachmentCleanupTasks(ctx, &store.FindAttachmentCleanupTask{IDList: claimedIDs})
}

// listMySQLDueCleanupTaskIDs selects the ids a claim round may take: pending
// tasks whose backoff elapsed, plus processing claims whose lease expired.
// Rows are closed by defer so the caller can run claim updates on the same tx.
func listMySQLDueCleanupTaskIDs(ctx context.Context, tx *sql.Tx, nowTs, staleBeforeTs int64, limit int) ([]int32, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM attachment_cleanup_task
		WHERE (status = ? AND next_retry_ts <= ?)
		   OR (status = ? AND claimed_at < ?)
		ORDER BY id ASC LIMIT ?`,
		store.AttachmentCleanupStatusPending, nowTs,
		store.AttachmentCleanupStatusProcessing, staleBeforeTs, limit,
	)
	if err != nil {
		return nil, errors.Wrap(err, "failed to select due cleanup tasks")
	}
	defer rows.Close()

	ids := make([]int32, 0)
	for rows.Next() {
		var id int32
		if err := rows.Scan(&id); err != nil {
			return nil, errors.Wrap(err, "failed to read due cleanup task id")
		}
		ids = append(ids, id)
	}
	return ids, errors.Wrap(rows.Err(), "failed to iterate due cleanup tasks")
}

func (d *DB) UpdateAttachmentCleanupTask(ctx context.Context, task *store.AttachmentCleanupTask) error {
	result, err := d.db.ExecContext(ctx, `UPDATE attachment_cleanup_task
		SET status = ?, attempts = ?, last_error = ?, next_retry_ts = ?, claimed_at = ?, updated_ts = ?
		WHERE id = ?`,
		task.Status, task.Attempts, task.LastError, task.NextRetryTs, task.ClaimedAt, task.UpdatedTs, task.ID,
	)
	if err != nil {
		return errors.Wrap(err, "failed to update attachment cleanup task")
	}
	if affected, err := result.RowsAffected(); err != nil {
		return errors.Wrap(err, "failed to count cleanup task update")
	} else if affected != 1 {
		return errors.Errorf("attachment cleanup task %d not found", task.ID)
	}
	return nil
}

// ListAttachmentStorageObjectRefs returns metadata-only descriptors of live
// LOCAL/S3 attachments for the reuse guard.
func (d *DB) ListAttachmentStorageObjectRefs(ctx context.Context) ([]*store.AttachmentStorageObjectRef, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id, uid, storage_type, reference, payload
		FROM attachment WHERE storage_type IN (?, ?)`,
		attachmentStorageTypeString(storepb.AttachmentStorageType_LOCAL),
		attachmentStorageTypeString(storepb.AttachmentStorageType_S3),
	)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list attachment storage refs")
	}
	defer rows.Close()

	refs := make([]*store.AttachmentStorageObjectRef, 0)
	for rows.Next() {
		ref := &store.AttachmentStorageObjectRef{}
		var storageType string
		var payloadBytes []byte
		if err := rows.Scan(&ref.ID, &ref.UID, &storageType, &ref.Reference, &payloadBytes); err != nil {
			return nil, errors.Wrap(err, "failed to scan attachment storage ref")
		}
		ref.StorageType = storepb.AttachmentStorageType(storepb.AttachmentStorageType_value[storageType])
		payload := &storepb.AttachmentPayload{}
		if len(payloadBytes) > 0 {
			if err := protojsonUnmarshaler.Unmarshal(payloadBytes, payload); err != nil {
				return nil, errors.Wrap(err, "failed to unmarshal attachment payload")
			}
		}
		ref.Payload = payload
		refs = append(refs, ref)
	}
	return refs, errors.Wrap(rows.Err(), "failed to read attachment storage refs")
}

func removeMySQLCleanupTaskID(ids []int32, target int32) []int32 {
	out := ids[:0]
	for _, id := range ids {
		if id != target {
			out = append(out, id)
		}
	}
	return out
}

-- Recoverable cleanup queue for attachment storage objects whose database
-- rows were deleted before the object could be removed. A task is written in
-- the same transaction as the memo/attachment deletion, so a storage outage
-- or process restart can never leave the object without a cleanup entry.
-- IF NOT EXISTS keeps the migration idempotent when the version marker is
-- rolled back over a schema already initialized from LATEST.sql.
CREATE TABLE IF NOT EXISTS attachment_cleanup_task (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  uid TEXT NOT NULL UNIQUE,
  attachment_uid TEXT NOT NULL UNIQUE,
  attachment_id INTEGER NOT NULL DEFAULT 0,
  memo_id INTEGER,
  source TEXT NOT NULL DEFAULT '',
  storage_type TEXT NOT NULL DEFAULT '',
  reference TEXT NOT NULL DEFAULT '',
  object_key TEXT NOT NULL DEFAULT '',
  storage_id TEXT NOT NULL DEFAULT '',
  payload TEXT NOT NULL DEFAULT '{}',
  status TEXT NOT NULL DEFAULT 'pending',
  attempts INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  next_retry_ts BIGINT NOT NULL DEFAULT 0,
  claimed_at BIGINT NOT NULL DEFAULT 0,
  created_ts BIGINT NOT NULL DEFAULT (strftime('%s', 'now')),
  updated_ts BIGINT NOT NULL DEFAULT (strftime('%s', 'now'))
);

-- The worker claims the oldest due pending tasks first; stale processing
-- claims are reclaimed after the lease expires.
CREATE INDEX IF NOT EXISTS idx_attachment_cleanup_task_due ON attachment_cleanup_task(status, next_retry_ts);

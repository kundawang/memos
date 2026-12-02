-- Recoverable cleanup queue for attachment storage objects whose database
-- rows were deleted before the object could be removed. A task is written in
-- the same transaction as the memo/attachment deletion, so a storage outage
-- or process restart can never leave the object without a cleanup entry.
-- CREATE TABLE IF NOT EXISTS with the lookup index inline keeps the migration
-- idempotent when the version marker is rolled back over a schema already
-- initialized from LATEST.sql (MySQL has no CREATE INDEX IF NOT EXISTS).
CREATE TABLE IF NOT EXISTS `attachment_cleanup_task` (
  `id` INT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  `uid` VARCHAR(256) NOT NULL UNIQUE,
  `attachment_uid` VARCHAR(256) NOT NULL UNIQUE,
  `attachment_id` INT NOT NULL DEFAULT 0,
  `memo_id` INT DEFAULT NULL,
  `source` VARCHAR(64) NOT NULL DEFAULT '',
  `storage_type` VARCHAR(256) NOT NULL DEFAULT '',
  `reference` TEXT NOT NULL DEFAULT (''),
  `object_key` TEXT NOT NULL DEFAULT (''),
  `storage_id` VARCHAR(256) NOT NULL DEFAULT '',
  `payload` TEXT NOT NULL,
  `status` VARCHAR(32) NOT NULL DEFAULT 'pending',
  `attempts` INT NOT NULL DEFAULT 0,
  `last_error` TEXT NOT NULL,
  `next_retry_ts` BIGINT NOT NULL DEFAULT 0,
  `claimed_at` BIGINT NOT NULL DEFAULT 0,
  `created_ts` BIGINT NOT NULL DEFAULT 0,
  `updated_ts` BIGINT NOT NULL DEFAULT 0,
  KEY `idx_attachment_cleanup_task_due` (`status`, `next_retry_ts`)
);

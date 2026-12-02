// Package attachmentcleanup runs the durable lifecycle that removes attachment
// storage objects after their database rows (and the memo set that owned
// them) have been deleted.
//
// Deletion transactions write attachment_cleanup_task rows in the same
// transaction as the row deletions. A worker round claims due tasks, applies
// the reuse safety guard, deletes the object through the store's storage
// path, and records a terminal or retryable state. Transient storage failures
// reschedule with exponential backoff; the retry budget ends in the terminal
// failed state. A process restart simply starts a new runner over the same
// rows, and claims whose lease expired are reclaimed.
package attachmentcleanup

import (
	"context"
	"log/slog"
	"time"

	"github.com/pkg/errors"

	"github.com/usememos/memos/store"
)

const (
	defaultBatchSize     = 50
	defaultMaxAttempts   = 12
	defaultBaseBackoff   = 30 * time.Second
	defaultMaxBackoff    = 30 * time.Minute
	defaultLeaseTimeout  = 5 * time.Minute
	defaultRoundInterval = time.Minute
	taskDeleteTimeout    = 30 * time.Second
	maxLastErrorLength   = 1000
)

// Policy tunes a runner. The zero value is not usable directly; NewRunner
// fills production defaults. Tests pass an explicit Policy with zero backoff
// and a short retry budget for deterministic rounds.
type Policy struct {
	// BatchSize is the maximum number of tasks claimed in one round.
	BatchSize int
	// MaxAttempts is the per-task processing budget; exhausting it moves the
	// task to the terminal failed state.
	MaxAttempts int
	// BaseBackoff is the delay after the first failure; zero disables
	// backoff (used by tests).
	BaseBackoff time.Duration
	// MaxBackoff caps exponential backoff; zero means no cap when BaseBackoff
	// is positive.
	MaxBackoff time.Duration
	// LeaseTimeout is how long a processing claim is trusted before another
	// round may reclaim it after a worker crash.
	LeaseTimeout time.Duration
	// Interval is the background loop's round period.
	Interval time.Duration
	// Now is the clock used for due timestamps and backoff.
	Now func() time.Time
	// Deleter overrides the default store-backed object deletion. Tests use
	// it for fault injection; production leaves it nil.
	Deleter ObjectDeleter
}

// DefaultPolicy returns the production retry/round tuning.
func DefaultPolicy() Policy {
	return Policy{
		BatchSize:    defaultBatchSize,
		MaxAttempts:  defaultMaxAttempts,
		BaseBackoff:  defaultBaseBackoff,
		MaxBackoff:   defaultMaxBackoff,
		LeaseTimeout: defaultLeaseTimeout,
		Interval:     defaultRoundInterval,
		Now:          time.Now,
	}
}

func (p Policy) withDefaults() Policy {
	if p.BatchSize <= 0 {
		p.BatchSize = defaultBatchSize
	}
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = defaultMaxAttempts
	}
	if p.LeaseTimeout <= 0 {
		p.LeaseTimeout = defaultLeaseTimeout
	}
	if p.Interval <= 0 {
		p.Interval = defaultRoundInterval
	}
	if p.Now == nil {
		p.Now = time.Now
	}
	return p
}

// ObjectDeleter removes one task's storage object. The default implementation
// delegates to Store.DeleteAttachmentStorageWithInstanceSetting so the
// existing storage resolution, failpoint hooks and derived-cache cleanup all
// apply unchanged.
type ObjectDeleter interface {
	DeleteAttachmentObject(ctx context.Context, task *store.AttachmentCleanupTask) error
}

// StoreDeleter deletes the task snapshot through the store storage path.
type StoreDeleter struct {
	Store *store.Store
}

// DeleteAttachmentObject implements ObjectDeleter.
func (d StoreDeleter) DeleteAttachmentObject(ctx context.Context, task *store.AttachmentCleanupTask) error {
	return d.Store.DeleteAttachmentStorageWithInstanceSetting(ctx, task.ToAttachment(), nil)
}

// RoundReport summarizes one processing round.
type RoundReport struct {
	Claimed      int
	Succeeded    int
	Skipped      int
	Retried      int
	DeadLettered int
}

// Runner processes the cleanup queue. It is safe to use from the request
// path (one best-effort round after a deletion) and from the server's
// background loop; claims are conditional in the database so concurrent
// runners or replicas never process the same task twice.
type Runner struct {
	store   *store.Store
	policy  Policy
	deleter ObjectDeleter
}

// NewRunner creates a Runner over st with the given policy.
func NewRunner(st *store.Store, policy Policy) *Runner {
	policy = policy.withDefaults()
	deleter := policy.Deleter
	if deleter == nil {
		deleter = StoreDeleter{Store: st}
	}
	return &Runner{store: st, policy: policy, deleter: deleter}
}

// RunOnce claims and processes one batch of due tasks. Per-task failures are
// recorded on the task and never abort the round; a claim/query failure is
// returned so callers can log and retry on the next round.
func (r *Runner) RunOnce(ctx context.Context) (RoundReport, error) {
	report := RoundReport{}
	now := r.policy.Now()
	nowTs := now.Unix()
	staleBeforeTs := now.Add(-r.policy.LeaseTimeout).Unix()

	tasks, err := r.store.ClaimDueAttachmentCleanupTasks(ctx, nowTs, staleBeforeTs, r.policy.BatchSize)
	if err != nil {
		return report, errors.Wrap(err, "claim attachment cleanup tasks")
	}
	report.Claimed = len(tasks)
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		r.processTask(ctx, task, &report)
	}
	return report, nil
}

// Run drives periodic rounds until ctx is canceled. It runs one round
// immediately so a restart drains tasks left by the previous process without
// waiting for the first tick.
func (r *Runner) Run(ctx context.Context) {
	r.runRound(ctx)
	ticker := time.NewTicker(r.policy.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.runRound(ctx)
		}
	}
}

func (r *Runner) runRound(ctx context.Context) {
	report, err := r.RunOnce(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("attachment cleanup round failed", slog.Any("error", err))
		}
		return
	}
	if report.Claimed > 0 {
		slog.Info("attachment cleanup round completed",
			slog.Int("claimed", report.Claimed),
			slog.Int("succeeded", report.Succeeded),
			slog.Int("skipped", report.Skipped),
			slog.Int("retried", report.Retried),
			slog.Int("dead_lettered", report.DeadLettered),
		)
	}
}

func (r *Runner) processTask(parentCtx context.Context, task *store.AttachmentCleanupTask, report *RoundReport) {
	// Detach from the caller's cancellation for the bounded deletion attempt:
	// a request disconnect must not leave the object half-handled or burn the
	// attempt. Values (including test failpoints) still propagate.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), taskDeleteTimeout)
	defer cancel()

	// Safety guard first: never delete an object a live attachment now
	// references (a later upload or restore reused the coordinates).
	inUse, err := r.store.AttachmentCleanupObjectInUse(ctx, task)
	if err != nil {
		r.rescheduleFailure(ctx, task, errors.Wrap(err, "reuse guard"), report)
		return
	}
	if inUse {
		task.Status = store.AttachmentCleanupStatusSkipped
		task.LastError = "object is still referenced by a live attachment; cleanup skipped"
		task.NextRetryTs = 0
		if updateErr := r.store.UpdateAttachmentCleanupTask(ctx, task); updateErr != nil {
			slog.Error("failed to record skipped cleanup task", slog.Int("taskID", int(task.ID)), slog.Any("error", updateErr))
			return
		}
		report.Skipped++
		slog.Info("attachment cleanup skipped because the object was reused",
			slog.Int("taskID", int(task.ID)), slog.String("attachmentUID", task.AttachmentUID))
		return
	}

	if err := r.deleter.DeleteAttachmentObject(ctx, task); err != nil {
		r.rescheduleFailure(ctx, task, err, report)
		return
	}

	task.Status = store.AttachmentCleanupStatusSucceeded
	task.LastError = ""
	task.NextRetryTs = 0
	if err := r.store.UpdateAttachmentCleanupTask(ctx, task); err != nil {
		// The object is gone but the success write failed; the task stays
		// processing until the lease expires and the next round deletes
		// idempotently (local NotExist and S3 delete are both success).
		slog.Error("failed to record successful cleanup task", slog.Int("taskID", int(task.ID)), slog.Any("error", err))
		return
	}
	report.Succeeded++
}

// rescheduleFailure records one failed attempt. Under the budget the task
// returns to pending with exponential backoff; at the budget it becomes the
// terminal failed dead-letter state and is never claimed again.
func (r *Runner) rescheduleFailure(ctx context.Context, task *store.AttachmentCleanupTask, cause error, report *RoundReport) {
	task.Attempts++
	task.LastError = truncateError(cause.Error())

	if task.Attempts >= r.policy.MaxAttempts {
		task.Status = store.AttachmentCleanupStatusFailed
		task.NextRetryTs = 0
		if err := r.store.UpdateAttachmentCleanupTask(ctx, task); err != nil {
			slog.Error("failed to record dead-letter cleanup task", slog.Int("taskID", int(task.ID)), slog.Any("error", err))
			return
		}
		report.DeadLettered++
		slog.Warn("attachment cleanup task exhausted its retry budget",
			slog.Int("taskID", int(task.ID)),
			slog.String("attachmentUID", task.AttachmentUID),
			slog.Int("attempts", task.Attempts),
			slog.String("lastError", task.LastError),
		)
		return
	}

	delay := backoffDelay(task.Attempts, r.policy)
	task.Status = store.AttachmentCleanupStatusPending
	task.NextRetryTs = r.policy.Now().Add(delay).Unix()
	if err := r.store.UpdateAttachmentCleanupTask(ctx, task); err != nil {
		slog.Error("failed to reschedule cleanup task", slog.Int("taskID", int(task.ID)), slog.Any("error", err))
		return
	}
	report.Retried++
	slog.Warn("attachment cleanup attempt failed; scheduled retry",
		slog.Int("taskID", int(task.ID)),
		slog.String("attachmentUID", task.AttachmentUID),
		slog.Int("attempt", task.Attempts),
		slog.Duration("backoff", delay),
		slog.String("error", task.LastError),
	)
}

// backoffDelay returns exponential backoff for the given 1-based attempt.
// A zero BaseBackoff (tests) yields an immediate retry.
func backoffDelay(attempt int, policy Policy) time.Duration {
	if policy.BaseBackoff <= 0 {
		return 0
	}
	delay := policy.BaseBackoff
	for range attempt - 1 {
		delay *= 2
		if policy.MaxBackoff > 0 && delay >= policy.MaxBackoff {
			return policy.MaxBackoff
		}
	}
	if policy.MaxBackoff > 0 && delay > policy.MaxBackoff {
		return policy.MaxBackoff
	}
	return delay
}

func truncateError(message string) string {
	if len(message) <= maxLastErrorLength {
		return message
	}
	return message[:maxLastErrorLength]
}

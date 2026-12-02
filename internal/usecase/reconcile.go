package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

// ReconcileOptions configures the reconciler. Zero values take the defaults.
type ReconcileOptions struct {
	// StaleAfter is how long a row must stay untouched before the reconciler
	// looks at it, so requests still in flight are never disturbed.
	StaleAfter time.Duration // default 15m
	// AbandonAfter is how long a multipart upload may stay open: past it,
	// an upload that is still receiving no completion is aborted.
	AbandonAfter time.Duration // default 24h
	// Lease is how long claimed rows stay reserved for this run.
	Lease     time.Duration // default 5m
	BatchSize int           // rows per claim; default 100
	Now       func() time.Time
	Log       *slog.Logger
}

// ReconcileReport counts what one or more batches did.
type ReconcileReport struct {
	Claimed int // rows examined
	Ready   int // finished: the object was there
	Failed  int // the write never completed (or was abandoned)
	Purged  int // storage of failed/deleted rows cleaned
	Skipped int // nothing to do yet (an upload still open) or moved concurrently
	Errors  int // left for a later run (the lease expires and they come back)
}

func (r *ReconcileReport) add(o ReconcileReport) {
	r.Claimed += o.Claimed
	r.Ready += o.Ready
	r.Failed += o.Failed
	r.Purged += o.Purged
	r.Skipped += o.Skipped
	r.Errors += o.Errors
}

// Reconciler repairs what the dual write leaves behind when a step fails or
// the process dies halfway:
//
//   - pending rows: the object was stored (→ ready) or never was (→ failed);
//   - uploading rows: assembled but not recorded (→ ready after checking the
//     content), upload gone (→ failed), or open for too long (→ aborted and
//     failed); uploads still within AbandonAfter are left alone;
//   - failed and deleted rows: their object and open upload are removed and
//     the row is marked purged.
//
// Several instances can run it at once: ClaimStale hands each one a
// disjoint batch, and every status change is a compare-and-set, so a client
// request finishing the same file at the same time wins cleanly.
type Reconciler struct {
	files FileStorage
	parts MultipartStorage
	repo  FileRepository
	opts  ReconcileOptions
	log   *slog.Logger
}

func NewReconciler(files FileStorage, parts MultipartStorage, repo FileRepository, opts ReconcileOptions) *Reconciler {
	if opts.StaleAfter <= 0 {
		opts.StaleAfter = 15 * time.Minute
	}
	if opts.AbandonAfter <= 0 {
		opts.AbandonAfter = 24 * time.Hour
	}
	if opts.Lease <= 0 {
		opts.Lease = 5 * time.Minute
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 100
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Reconciler{files: files, parts: parts, repo: repo, opts: opts, log: loggerOrDiscard(opts.Log)}
}

// Run reconciles every interval until ctx is done.
func (r *Reconciler) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		report, err := r.Drain(ctx)
		if err != nil && ctx.Err() == nil {
			r.log.ErrorContext(ctx, "reconcile failed", "err", err)
		}
		if report.Claimed > 0 {
			r.log.InfoContext(ctx, "reconciled",
				"claimed", report.Claimed, "ready", report.Ready, "failed", report.Failed,
				"purged", report.Purged, "skipped", report.Skipped, "errors", report.Errors)
		}
	}
}

// Drain runs batches until one comes back short of BatchSize.
func (r *Reconciler) Drain(ctx context.Context) (ReconcileReport, error) {
	var total ReconcileReport
	for {
		report, err := r.RunOnce(ctx)
		total.add(report)
		if err != nil || report.Claimed < r.opts.BatchSize || ctx.Err() != nil {
			return total, err
		}
	}
}

// RunOnce claims one batch of rows and reconciles each of them. A failure on
// one row is logged and counted; the others still run.
func (r *Reconciler) RunOnce(ctx context.Context) (ReconcileReport, error) {
	recs, err := r.repo.ClaimStale(ctx, ClaimOptions{
		StaleAfter: r.opts.StaleAfter, Lease: r.opts.Lease, Limit: r.opts.BatchSize,
	})
	if err != nil {
		return ReconcileReport{}, fmt.Errorf("claim: %w", err)
	}
	report := ReconcileReport{Claimed: len(recs)}
	for _, rec := range recs {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		outcome, err := r.reconcile(ctx, rec)
		if err != nil {
			report.Errors++
			r.log.WarnContext(ctx, "could not reconcile file; retried after the lease",
				"id", rec.ID, "status", rec.Status, "err", err)
			continue
		}
		report.add(outcome)
	}
	return report, nil
}

func (r *Reconciler) reconcile(ctx context.Context, rec domain.FileRecord) (ReconcileReport, error) {
	switch rec.Status {
	case domain.StatusPending:
		return r.pending(ctx, rec)
	case domain.StatusUploading:
		return r.uploading(ctx, rec)
	case domain.StatusFailed, domain.StatusDeleted:
		return r.purge(ctx, rec)
	default:
		return ReconcileReport{Skipped: 1}, nil
	}
}

// pending: a simple upload stores the object before marking the row ready,
// so an object means only the last step was lost. A pending multipart row
// never got its storage upload recorded; the lifecycle rule removes it.
func (r *Reconciler) pending(ctx context.Context, rec domain.FileRecord) (ReconcileReport, error) {
	obj, err := r.files.Stat(ctx, rec.Key)
	switch {
	case err == nil:
		return r.move(ctx, rec, domain.StatusReady, obj.Size)
	case errors.Is(err, domain.ErrNotFound):
		return r.fail(ctx, rec)
	default:
		return ReconcileReport{}, fmt.Errorf("stat object: %w", err)
	}
}

func (r *Reconciler) uploading(ctx context.Context, rec domain.FileRecord) (ReconcileReport, error) {
	// Assembled but never recorded: finish it, checking the content as
	// Complete would have.
	obj, err := checkContent(ctx, r.files, rec.Key)
	switch {
	case err == nil:
		return r.move(ctx, rec, domain.StatusReady, obj.Size)
	case errors.Is(err, domain.ErrContentTypeMismatch):
		return r.fail(ctx, rec) // fail also removes the object
	case !errors.Is(err, domain.ErrNotFound):
		return ReconcileReport{}, fmt.Errorf("check object: %w", err)
	}

	_, err = r.parts.ListParts(ctx, rec.Key, rec.UploadID)
	switch {
	case errors.Is(err, domain.ErrUploadNotFound):
		return r.fail(ctx, rec) // aborted by the lifecycle rule or never completed
	case err != nil:
		return ReconcileReport{}, fmt.Errorf("list parts: %w", err)
	case r.opts.Now().Sub(rec.UpdatedAt) >= r.opts.AbandonAfter:
		return r.fail(ctx, rec)
	default:
		return ReconcileReport{Skipped: 1}, nil // parts may still be arriving
	}
}

// fail marks the row failed and cleans its storage right away.
func (r *Reconciler) fail(ctx context.Context, rec domain.FileRecord) (ReconcileReport, error) {
	report, err := r.move(ctx, rec, domain.StatusFailed, 0)
	if err != nil || report.Failed == 0 {
		return report, err
	}
	rec.Status = domain.StatusFailed
	purged, err := r.purge(ctx, rec)
	report.add(purged)
	return report, err
}

// move is a compare-and-set from the claimed status: if a client request
// moved the row meanwhile, it wins and the row is skipped.
func (r *Reconciler) move(ctx context.Context, rec domain.FileRecord, to domain.Status, size int64) (ReconcileReport, error) {
	_, err := r.repo.Transition(ctx, StatusChange{ID: rec.ID, From: rec.Status, To: to, Size: size})
	switch {
	case errors.Is(err, domain.ErrStatusConflict):
		return ReconcileReport{Skipped: 1}, nil
	case err != nil:
		return ReconcileReport{}, fmt.Errorf("move %s -> %s: %w", rec.Status, to, err)
	case to == domain.StatusReady:
		return ReconcileReport{Ready: 1}, nil
	default:
		return ReconcileReport{Failed: 1}, nil
	}
}

// purge removes whatever a failed or deleted file may have left in the
// storage (both calls are idempotent) and records it.
func (r *Reconciler) purge(ctx context.Context, rec domain.FileRecord) (ReconcileReport, error) {
	if err := r.files.Delete(ctx, rec.Key); err != nil {
		return ReconcileReport{}, fmt.Errorf("delete object: %w", err)
	}
	if rec.UploadID != "" {
		err := r.parts.AbortMultipart(ctx, rec.Key, rec.UploadID)
		if err != nil && !errors.Is(err, domain.ErrUploadNotFound) {
			return ReconcileReport{}, fmt.Errorf("abort upload: %w", err)
		}
	}
	if err := r.repo.MarkPurged(ctx, rec.ID); err != nil {
		return ReconcileReport{}, fmt.Errorf("mark purged: %w", err)
	}
	return ReconcileReport{Purged: 1}, nil
}

package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

const (
	maintenancePollInterval      = time.Minute
	maintenanceHistoryInterval   = time.Hour
	maintenanceOrphanUploadGrace = 24 * time.Hour
)

type maintenanceSettings interface {
	Int(ctx context.Context, mailboxID, key string) (int, error)
}

type orphanUploadCleaner interface {
	CleanupOrphans(ctx context.Context, grace time.Duration) (int, error)
}

type maintenanceReport struct {
	RetentionDays int
	Cutoff        time.Time
	Attempts      int64
	Jobs          int64
	Unsubscribes  int64
	Uploads       int
}

// maintenanceWorker runs storage-only retention cleanup on its own goroutine.
// It never touches provider throttles or the sync/delivery worker locks.
type maintenanceWorker struct {
	store        domain.Store
	settings     maintenanceSettings
	cleaner      orphanUploadCleaner
	paused       func() bool
	clock        func() time.Time
	logf         func(format string, args ...any)
	pollInterval time.Duration
	interval     time.Duration
	orphanGrace  time.Duration
}

func newMaintenanceWorker(r *Runtime, core *Core) *maintenanceWorker {
	return &maintenanceWorker{
		store:        core.Store,
		settings:     core.Settings,
		cleaner:      core.Compose,
		paused:       r.Paused,
		clock:        func() time.Time { return time.Now().UTC() },
		logf:         log.Printf,
		pollInterval: maintenancePollInterval,
		interval:     maintenanceHistoryInterval,
		orphanGrace:  maintenanceOrphanUploadGrace,
	}
}

func (w *maintenanceWorker) poll() time.Duration {
	if w.pollInterval > 0 {
		return w.pollInterval
	}
	return maintenancePollInterval
}

func (w *maintenanceWorker) historyInterval() time.Duration {
	if w.interval > 0 {
		return w.interval
	}
	return maintenanceHistoryInterval
}

func (w *maintenanceWorker) uploadGrace() time.Duration {
	if w.orphanGrace > 0 {
		return w.orphanGrace
	}
	return maintenanceOrphanUploadGrace
}

func (w *maintenanceWorker) now() time.Time {
	if w.clock != nil {
		return w.clock()
	}
	return time.Now().UTC()
}

func (w *maintenanceWorker) isPaused() bool {
	return w.paused != nil && w.paused()
}

func (w *maintenanceWorker) logFailure(err error) {
	if err == nil {
		return
	}
	if w.logf != nil {
		w.logf("maintenance cleanup failed: %v", err)
		return
	}
	log.Printf("maintenance cleanup failed: %v", err)
}

// Run blocks until ctx is canceled. The first eligible pass runs immediately;
// later passes are throttled to maintenanceHistoryInterval while the loop
// wakes periodically so a pause/resume is observed promptly.
func (w *maintenanceWorker) Run(ctx context.Context) {
	lastRun := time.Time{}
	w.tick(ctx, &lastRun)
	timer := time.NewTimer(w.poll())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			w.tick(ctx, &lastRun)
			timer.Reset(w.poll())
		}
	}
}

func (w *maintenanceWorker) tick(ctx context.Context, lastRun *time.Time) {
	if ctx.Err() != nil || w.isPaused() {
		return
	}
	now := w.now()
	if !lastRun.IsZero() && now.Sub(*lastRun) < w.historyInterval() {
		return
	}
	if _, err := w.runOnce(ctx, now); err != nil {
		if ctx.Err() == nil && !w.isPaused() {
			w.logFailure(err)
		}
		return
	}
	*lastRun = now
}

func (w *maintenanceWorker) runOnce(ctx context.Context, now time.Time) (maintenanceReport, error) {
	var report maintenanceReport
	if ctx.Err() != nil {
		return report, ctx.Err()
	}
	if w.isPaused() {
		return report, nil
	}
	if w.store == nil {
		return report, errors.New("maintenance: store unavailable")
	}
	if w.settings == nil {
		return report, errors.New("maintenance: settings unavailable")
	}
	if now.IsZero() {
		now = w.now()
	}

	days, err := w.settings.Int(ctx, "", settings.KeyHistoryRetention)
	if err != nil {
		return report, fmt.Errorf("read history retention: %w", err)
	}
	if days < 1 || days > 365 {
		return report, fmt.Errorf("invalid history retention days %d", days)
	}
	report.RetentionDays = days
	report.Cutoff = now.Add(-time.Duration(days) * 24 * time.Hour)

	var errs []error
	var attempts, jobs, unsubscribes int64
	err = w.store.InTx(ctx, func(st domain.Store) error {
		repo, ok := st.(domain.HistoryRetentionRepo)
		if !ok {
			return errors.New("history retention repository unavailable")
		}
		var err error
		if attempts, err = repo.DeleteFinishedAttemptsBefore(ctx, report.Cutoff); err != nil {
			return fmt.Errorf("delete send attempts: %w", err)
		}
		if jobs, err = repo.DeleteFinishedNotificationJobsBefore(ctx, report.Cutoff); err != nil {
			return fmt.Errorf("delete notification jobs: %w", err)
		}
		if unsubscribes, err = repo.DeleteFinishedUnsubscribeAttemptsBefore(ctx, report.Cutoff); err != nil {
			return fmt.Errorf("delete unsubscribe attempts: %w", err)
		}
		return nil
	})
	if err != nil {
		errs = append(errs, fmt.Errorf("history cleanup: %w", err))
	} else {
		report.Attempts = attempts
		report.Jobs = jobs
		report.Unsubscribes = unsubscribes
	}

	if err := ctx.Err(); err != nil {
		errs = append(errs, err)
		return report, errors.Join(errs...)
	}
	if w.isPaused() {
		return report, errors.Join(errs...)
	}
	if w.cleaner == nil {
		errs = append(errs, errors.New("orphan upload cleaner unavailable"))
		return report, errors.Join(errs...)
	}
	removed, err := w.cleaner.CleanupOrphans(ctx, w.uploadGrace())
	report.Uploads = removed
	if err != nil {
		errs = append(errs, fmt.Errorf("orphan upload cleanup: %w", err))
	}
	return report, errors.Join(errs...)
}

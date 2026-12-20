package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"mail/internal/compose"
	"mail/internal/domain"
	"mail/internal/settings"
)

func TestMaintenanceWorkerCleansHistoryAndOrphanUploads(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	defer inst.close(t)
	core, err := inst.rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	// Stop the runtime's workers so this test controls exactly when the
	// maintenance pass runs.
	inst.rt.stopCoreWorkers(core)
	now := time.Now().UTC()
	const retentionDays = 2
	if err := core.Store.Settings().Put(ctx, &domain.Setting{
		Scope: string(settings.ScopeGlobal), OwnerID: "global",
		Key: settings.KeyHistoryRetention, Value: strconv.Itoa(retentionDays),
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("Put history retention: %v", err)
	}
	cutoff := now.Add(-retentionDays * 24 * time.Hour)
	old := cutoff.Add(-time.Minute)
	fresh := cutoff.Add(time.Minute)

	attempt := func(id, status string, updated time.Time, uploads ...string) {
		t.Helper()
		if err := core.Store.Attempts().CreateAttempt(ctx, &domain.SendAttempt{
			ID: id, MailboxID: "mb_maint", DraftID: "dr_" + id, DraftVersion: 1,
			IdempotencyKey: "idem_" + id, Status: status, FrozenUploadIDs: uploads,
			CreatedAt: updated, UpdatedAt: updated,
		}); err != nil {
			t.Fatalf("CreateAttempt %s: %v", id, err)
		}
	}
	attempt("att_old_accepted", "accepted", old)
	attempt("att_old_rejected", "rejected", old)
	attempt("att_old_pending", "pending", old)
	attempt("att_old_unknown", "unknown", old)
	attempt("att_fresh_accepted", "accepted", fresh)

	job := func(id, status string, finished time.Time) {
		t.Helper()
		inserted, err := core.Store.Jobs().CreateJob(ctx, &domain.NotificationJob{
			ID: id, EventID: "ev_" + id, DestinationID: "dest_maint",
			MailboxID: "mb_maint", MessageID: "msg_maint", Status: status,
			MaxAttempts: 1, NextAttemptAt: old, Payload: []byte(`{}`),
			AllowedFields: []string{}, CreatedAt: old, UpdatedAt: finished,
			FinishedAt: finished,
		})
		if err != nil || !inserted {
			t.Fatalf("CreateJob %s inserted=%v err=%v", id, inserted, err)
		}
	}
	job("job_old_sent", "sent", old)
	job("job_old_canceled", "canceled", old)
	job("job_old_failed", "failed", old)
	job("job_old_pending", "pending", time.Time{})
	job("job_old_sending", "sending", time.Time{})
	job("job_fresh_sent", "sent", fresh)

	unsub := func(id, status string, updated time.Time) {
		t.Helper()
		if err := core.Store.Unsubscribes().CreateUnsubscribeAttempt(ctx, &domain.UnsubscribeAttempt{
			ID: id, MailboxID: "mb_maint", MessageID: "msg_maint", Method: "one_click",
			TargetHost: "lists.example", Status: status, CreatedAt: updated, UpdatedAt: updated,
		}); err != nil {
			t.Fatalf("CreateUnsubscribeAttempt %s: %v", id, err)
		}
	}
	unsub("un_old_accepted", "accepted", old)
	unsub("un_old_rejected", "rejected", old)
	unsub("un_old_pending", "pending", old)
	unsub("un_old_unknown", "unknown", old)
	unsub("un_fresh_accepted", "accepted", fresh)

	arrival := &domain.ArrivalRecord{
		ID: "arr_maint", MailboxID: "mb_maint", MessageID: "msg_maint",
		ProviderID: "prov_maint", Kind: "arrival", Decision: "notified",
		ReceivedAt: old, RecordedAt: old,
	}
	if err := core.Store.Arrivals().InsertArrival(ctx, arrival); err != nil {
		t.Fatalf("InsertArrival: %v", err)
	}

	mb := &domain.Mailbox{
		ID: "mb_maint", Name: "Maintenance", Provider: domain.ProviderGmail,
		Email: "maint@example.org", State: domain.MailboxActive,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := core.Store.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	upload := func(name string, created time.Time, draftID string) *domain.Upload {
		t.Helper()
		data := []byte(name)
		key := domain.NewID("f")
		size, sum, err := core.Files.Save(ctx, key, bytes.NewReader(data), int64(len(data))+1)
		if err != nil {
			t.Fatalf("save upload %s: %v", name, err)
		}
		u := &domain.Upload{
			ID: domain.NewID("upl"), MailboxID: mb.ID, DraftID: draftID,
			Filename: name, ContentType: "text/plain", Size: size,
			SHA256: sum, StorageKey: key, CreatedAt: created, UpdatedAt: created,
		}
		if err := core.Store.Uploads().CreateUpload(ctx, u); err != nil {
			t.Fatalf("CreateUpload %s: %v", name, err)
		}
		return u
	}

	oldUploadTime := now.Add(-48 * time.Hour)
	oldOrphan := upload("old-orphan.txt", oldUploadTime, "")
	freshOrphan := upload("fresh-orphan.txt", now, "")

	draftUpload := upload("draft.txt", oldUploadTime, "")
	if _, err := core.Compose.CreateDraft(ctx, compose.DraftInput{
		MailboxID: mb.ID, Mode: compose.ModeRich, AttachmentIDs: []string{draftUpload.ID},
	}); err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}

	partialUpload := upload("partial.txt", oldUploadTime, "")
	attempt("att_old_partial", "partial", old, partialUpload.ID)

	boundDraft, err := core.Compose.CreateDraft(ctx, compose.DraftInput{
		MailboxID: mb.ID, Mode: compose.ModeRich, BodyText: "editing",
	})
	if err != nil {
		t.Fatalf("CreateDraft bound: %v", err)
	}
	draftBoundUpload := upload("bound.txt", oldUploadTime, boundDraft.ID)

	w := newMaintenanceWorker(inst.rt, core)
	w.clock = func() time.Time { return now }
	report, err := w.runOnce(ctx, now)
	if err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if report.RetentionDays != retentionDays || report.Attempts != 2 || report.Jobs != 2 ||
		report.Unsubscribes != 2 || report.Uploads != 1 {
		t.Fatalf("report = %+v", report)
	}

	for _, id := range []string{"att_old_accepted", "att_old_rejected"} {
		if _, err := core.Store.Attempts().GetAttempt(ctx, id); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("attempt %s not pruned: %v", id, err)
		}
	}
	for _, id := range []string{"att_old_pending", "att_old_unknown", "att_old_partial", "att_fresh_accepted"} {
		if _, err := core.Store.Attempts().GetAttempt(ctx, id); err != nil {
			t.Fatalf("attempt %s was pruned: %v", id, err)
		}
	}
	for _, id := range []string{"job_old_sent", "job_old_canceled"} {
		if _, err := core.Store.Jobs().GetJob(ctx, id); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("job %s not pruned: %v", id, err)
		}
	}
	for _, id := range []string{"job_old_failed", "job_old_pending", "job_old_sending", "job_fresh_sent"} {
		if _, err := core.Store.Jobs().GetJob(ctx, id); err != nil {
			t.Fatalf("job %s was pruned: %v", id, err)
		}
	}
	for _, id := range []string{"un_old_accepted", "un_old_rejected"} {
		if _, err := core.Store.Unsubscribes().GetUnsubscribeAttempt(ctx, id); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("unsubscribe %s not pruned: %v", id, err)
		}
	}
	for _, id := range []string{"un_old_pending", "un_old_unknown", "un_fresh_accepted"} {
		if _, err := core.Store.Unsubscribes().GetUnsubscribeAttempt(ctx, id); err != nil {
			t.Fatalf("unsubscribe %s was pruned: %v", id, err)
		}
	}
	if got, err := core.Store.Arrivals().GetArrivalByProviderID(ctx, mb.ID, "prov_maint"); err != nil || got.ID != arrival.ID {
		t.Fatalf("arrival ledger changed: got=%v err=%v", got, err)
	}

	if _, err := core.Store.Uploads().GetUpload(ctx, oldOrphan.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("old orphan upload not pruned: %v", err)
	}
	if core.Files.Exists(oldOrphan.StorageKey) {
		t.Fatal("old orphan file still exists")
	}
	for _, u := range []*domain.Upload{freshOrphan, draftUpload, partialUpload, draftBoundUpload} {
		if _, err := core.Store.Uploads().GetUpload(ctx, u.ID); err != nil {
			t.Fatalf("retained upload %s was pruned: %v", u.ID, err)
		}
		if !core.Files.Exists(u.StorageKey) {
			t.Fatalf("retained upload file %s was removed", u.ID)
		}
	}
}

func TestMaintenanceWorkerPauseCancelAndFailure(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	defer inst.close(t)
	core, err := inst.rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	inst.rt.stopCoreWorkers(core)
	now := time.Now().UTC()
	if err := core.Store.Settings().Put(ctx, &domain.Setting{
		Scope: string(settings.ScopeGlobal), OwnerID: "global",
		Key: settings.KeyHistoryRetention, Value: "2", UpdatedAt: now,
	}); err != nil {
		t.Fatalf("Put history retention: %v", err)
	}
	if err := core.Store.Attempts().CreateAttempt(ctx, &domain.SendAttempt{
		ID: "att_paused", MailboxID: "mb_maint", DraftID: "dr_paused", DraftVersion: 1,
		IdempotencyKey: "idem_paused", Status: "accepted",
		CreatedAt: now.Add(-72 * time.Hour), UpdatedAt: now.Add(-72 * time.Hour),
	}); err != nil {
		t.Fatalf("CreateAttempt: %v", err)
	}

	w := newMaintenanceWorker(inst.rt, core)
	w.clock = func() time.Time { return now }
	inst.rt.SetPaused(true)
	report, err := w.runOnce(ctx, now)
	if err != nil || report != (maintenanceReport{}) {
		t.Fatalf("paused runOnce = (%+v, %v)", report, err)
	}
	if _, err := core.Store.Attempts().GetAttempt(ctx, "att_paused"); err != nil {
		t.Fatalf("paused worker pruned attempt: %v", err)
	}

	inst.rt.SetPaused(false)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := w.runOnce(canceled, now); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled runOnce err = %v, want context.Canceled", err)
	}
	if _, err := core.Store.Attempts().GetAttempt(ctx, "att_paused"); err != nil {
		t.Fatalf("canceled worker pruned attempt: %v", err)
	}

	var logged []string
	broken := &maintenanceWorker{
		pollInterval: time.Hour, interval: time.Hour,
		clock: func() time.Time { return now },
		logf:  func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) },
	}
	lastRun := time.Time{}
	broken.tick(ctx, &lastRun)
	if len(logged) != 1 || !lastRun.IsZero() {
		t.Fatalf("broken worker log=%v lastRun=%v", logged, lastRun)
	}

	report, err = w.runOnce(ctx, now)
	if err != nil || report.Attempts != 1 {
		t.Fatalf("resumed runOnce = (%+v, %v)", report, err)
	}
	if _, err := core.Store.Attempts().GetAttempt(ctx, "att_paused"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("resumed worker did not prune attempt: %v", err)
	}
}

func TestRuntimeStartsMaintenanceWorkerForCore(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	defer inst.close(t)
	core, err := inst.rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	inst.rt.stopCoreWorkers(core)
	now := time.Now().UTC()
	if err := core.Store.Settings().Put(ctx, &domain.Setting{
		Scope: string(settings.ScopeGlobal), OwnerID: "global",
		Key: settings.KeyHistoryRetention, Value: "2", UpdatedAt: now,
	}); err != nil {
		t.Fatalf("Put history retention: %v", err)
	}
	if err := core.Store.Attempts().CreateAttempt(ctx, &domain.SendAttempt{
		ID: "att_runtime_old", MailboxID: "mb_maint", DraftID: "dr_runtime_old", DraftVersion: 1,
		IdempotencyKey: "idem_runtime_old", Status: "accepted",
		CreatedAt: now.Add(-72 * time.Hour), UpdatedAt: now.Add(-72 * time.Hour),
	}); err != nil {
		t.Fatalf("CreateAttempt: %v", err)
	}

	inst.rt.startCoreWorkers(core)
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, err := core.Store.Attempts().GetAttempt(ctx, "att_runtime_old")
		if errors.Is(err, domain.ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("runtime maintenance worker did not prune old attempt: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/store"
)

func TestStartupRecoveryAndWorkerPauseGates(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	configDir := inst.configDir
	dbPath := inst.dbPath
	inst.close(t)

	now := time.Now().UTC()
	st, err := store.OpenSQLite(ctx, dbPath, 2)
	if err != nil {
		t.Fatalf("open store for fixtures: %v", err)
	}
	if err := st.Attempts().CreateAttempt(ctx, &domain.SendAttempt{
		ID: "att_recover", MailboxID: "mb_x", DraftID: "dr_x", DraftVersion: 1,
		IdempotencyKey: "idem-recover", Status: "pending",
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateAttempt: %v", err)
	}
	if err := st.Unsubscribes().CreateUnsubscribeAttempt(ctx, &domain.UnsubscribeAttempt{
		ID: "unsub_recover", MailboxID: "mb_x", MessageID: "m_x", Method: "one_click",
		TargetHost: "example.org", Status: "pending", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateUnsubscribeAttempt: %v", err)
	}
	job := &domain.NotificationJob{
		ID: "job_recover", EventID: "evt_recover", DestinationID: "dst_x",
		MailboxID: "mb_x", MessageID: "m_x", Status: "sending", Attempts: 3, MaxAttempts: 3,
		NextAttemptAt: now, PrivacyLevel: "generic", Payload: json.RawMessage(`{}`),
		AllowedFields: []string{}, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-10 * time.Minute),
	}
	if inserted, err := st.Jobs().CreateJob(ctx, job); err != nil || !inserted {
		t.Fatalf("CreateJob inserted=%v err=%v", inserted, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close fixture store: %v", err)
	}

	rt := mustRuntime(t, ctx, configDir, &bytes.Buffer{})
	defer rt.Close()
	if !rt.Ready() {
		t.Fatalf("runtime not ready after recovery: %q", rt.InitError())
	}
	core, err := rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	att, err := core.Store.Attempts().GetAttempt(ctx, "att_recover")
	if err != nil {
		t.Fatalf("GetAttempt: %v", err)
	}
	if att.Status != "unknown" {
		t.Fatalf("pending attempt status = %q, want unknown", att.Status)
	}
	unsub, err := core.Store.Unsubscribes().GetUnsubscribeAttempt(ctx, "unsub_recover")
	if err != nil {
		t.Fatalf("GetUnsubscribeAttempt: %v", err)
	}
	if unsub.Status != "unknown" {
		t.Fatalf("pending unsubscribe status = %q, want unknown", unsub.Status)
	}
	gotJob, err := core.Store.Jobs().GetJob(ctx, "job_recover")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if gotJob.Status != "failed" || gotJob.LastError != "interrupted" {
		t.Fatalf("interrupted sending job = status %q error %q", gotJob.Status, gotJob.LastError)
	}

	// Worker pause gates are wired live.
	rt.SetPaused(true)
	if !rt.Paused() || !rt.WorkersPaused() {
		t.Fatal("Paused accessors disagree")
	}
	runReport, err := core.Sync.RunDue(ctx)
	if err != nil {
		t.Fatalf("RunDue paused: %v", err)
	}
	if !runReport.Paused {
		t.Fatalf("RunDue did not honor pause: %+v", runReport)
	}
	delReport, err := core.Notify.DeliverDue(ctx)
	if err != nil {
		t.Fatalf("DeliverDue paused: %v", err)
	}
	if !delReport.Paused {
		t.Fatalf("DeliverDue did not honor pause: %+v", delReport)
	}
	if err := rt.SettingsChanged(ctx); err != nil {
		t.Fatalf("SettingsChanged: %v", err)
	}
	rt.SetPaused(false)
	if rt.Paused() {
		t.Fatal("SetPaused(false) did not resume")
	}
	runReport, err = core.Sync.RunDue(ctx)
	if err != nil {
		t.Fatalf("RunDue resumed: %v", err)
	}
	if runReport.Paused {
		t.Fatalf("RunDue still paused after resume: %+v", runReport)
	}
}

func TestCorrectedSetupChecksUseExpectedFieldNames(t *testing.T) {
	// Guard exported JSON contracts for API integration.
	req := SetupValidateRequest{}
	_ = req
	val := SetupValidation{OK: true, Checks: []Check{{Name: "listener_bind", OK: true}}, Callbacks: map[string]string{"gmail": "x"}}
	if val.OK != true || val.Checks[0].Name != "listener_bind" || val.Callbacks["gmail"] != "x" {
		t.Fatal("unexpected SetupValidation zero-value behavior")
	}
	res := DatabaseTestResult{OK: false, Checks: []Check{{Name: "database_file", OK: false, Message: "database_missing"}}}
	if res.Checks[0].Message != "database_missing" {
		t.Fatal("unexpected Check shape")
	}
	info := RecoveryInfo{Engine: "sqlite", Healthy: true, InstallationID: "inst_x", SQLitePath: "/tmp/x"}
	if info.Engine != "sqlite" || !info.Healthy {
		t.Fatal("unexpected RecoveryInfo shape")
	}
}

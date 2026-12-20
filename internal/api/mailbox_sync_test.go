package api

import (
	"context"
	"sync"
	"testing"

	"mail/internal/app"
	"mail/internal/domain"
)

type triggerRecorder struct {
	mu  sync.Mutex
	ids []string
}

func (r *triggerRecorder) record(_ *app.Core, mailboxID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids = append(r.ids, mailboxID)
}

func (r *triggerRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.ids...)
}

func useTriggerRecorder(t *testing.T) *triggerRecorder {
	t.Helper()
	rec := &triggerRecorder{}
	orig := triggerInboxAsyncFn
	triggerInboxAsyncFn = rec.record
	t.Cleanup(func() {
		triggerInboxAsyncFn = orig
	})
	return rec
}

func createMailboxFormForTest(t *testing.T, email string) *normalizedMailboxInput {
	t.Helper()
	form, fields := normalizeMailboxInput(&mailboxInputBody{
		Name: "Created IMAP", Email: email, DisplayName: "Created",
		IMAP:       &mailboxImapInput{Host: "imap.example.test", Port: 993, TLSMode: "tls", Username: "imap-user", Password: "imap-secret"},
		SMTP:       &mailboxSmtpInput{Host: "smtp.example.test", Port: 587, TLSMode: "starttls", Username: "smtp-user", Password: "smtp-secret"},
		SentPolicy: "server",
	}, true)
	if len(fields) > 0 {
		t.Fatalf("normalize valid form: %#v", fields)
	}
	return form
}

func successfulProbesForTest() probeResults {
	return probeResults{
		IMAP: imapProbeResult{OK: true, Folders: []probeFolder{{ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true}}},
		SMTP: smtpProbeResult{OK: true},
	}
}

func TestMailAPICreateMailboxTriggersImmediateInboxSync(t *testing.T) {
	e := newMailTestEnv(t)
	rec := useTriggerRecorder(t)
	srv := NewServer(e.rt)
	e.rt.SetPaused(false)

	view, err := srv.createMailboxFromProbes(context.Background(), e.core, createMailboxFormForTest(t, "immediate@example.test"), successfulProbesForTest())
	if err != nil {
		t.Fatalf("createMailboxFromProbes: %v", err)
	}
	if !view.InitialSync {
		t.Fatalf("new mailbox view should report initialSync=true: %+v", view)
	}
	got := rec.snapshot()
	if len(got) != 1 || got[0] != view.ID {
		t.Fatalf("immediate trigger calls = %#v, want [%s]", got, view.ID)
	}
	stored, err := e.core.Store.Mailboxes().GetMailbox(context.Background(), view.ID)
	if err != nil {
		t.Fatalf("GetMailbox: %v", err)
	}
	if stored.State != domain.MailboxActive {
		t.Fatalf("created mailbox state = %q, want active", stored.State)
	}
}

func TestMailAPICreateMailboxDoesNotTriggerWhilePaused(t *testing.T) {
	e := newMailTestEnv(t)
	rec := useTriggerRecorder(t)
	srv := NewServer(e.rt)
	e.rt.SetPaused(true)

	view, err := srv.createMailboxFromProbes(context.Background(), e.core, createMailboxFormForTest(t, "paused@example.test"), successfulProbesForTest())
	if err != nil {
		t.Fatalf("createMailboxFromProbes: %v", err)
	}
	if got := rec.snapshot(); len(got) != 0 {
		t.Fatalf("paused create triggered sync: %#v", got)
	}
	stored, err := e.core.Store.Mailboxes().GetMailbox(context.Background(), view.ID)
	if err != nil {
		t.Fatalf("GetMailbox: %v", err)
	}
	if stored.State != domain.MailboxActive {
		t.Fatalf("created mailbox state = %q, want active", stored.State)
	}
}

func TestMailAPITriggerInboxForActiveMailboxHonorsStateAndPause(t *testing.T) {
	e := newMailTestEnv(t)
	rec := useTriggerRecorder(t)
	srv := NewServer(e.rt)
	active := &domain.Mailbox{ID: "mb_active_test", State: domain.MailboxActive}
	pausedMailbox := &domain.Mailbox{ID: "mb_paused_test", State: domain.MailboxPaused}

	e.rt.SetPaused(false)
	srv.triggerInboxForActiveMailbox(e.core, pausedMailbox, pausedMailbox.ID)
	srv.triggerInboxForActiveMailbox(e.core, nil, "mb_nil_test")
	if got := rec.snapshot(); len(got) != 0 {
		t.Fatalf("inactive/nil mailboxes triggered sync: %#v", got)
	}

	srv.triggerInboxForActiveMailbox(e.core, active, active.ID)
	if got := rec.snapshot(); len(got) != 1 || got[0] != active.ID {
		t.Fatalf("active mailbox trigger calls = %#v, want [%s]", got, active.ID)
	}

	e.rt.SetPaused(true)
	srv.triggerInboxForActiveMailbox(e.core, active, active.ID)
	if got := rec.snapshot(); len(got) != 1 {
		t.Fatalf("paused runtime triggered sync: %#v", got)
	}
}

package sync

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/mutationgen"
)

func TestIncrementalPageStaleGenerationKeepsCursorAndSkipsEvents(t *testing.T) {
	env := newSyncEnv(t)
	mb := env.addMailbox("mb", string(domain.ProviderIMAP), "imap.example.test")
	fp := env.providers.get("mb")
	now := env.clock.Now()
	setBoundary(fp, "b1")
	setSyncHook(fp, func(_ context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if req.Baseline {
			return domain.SyncPageResult{
				Events: []domain.SyncEvent{{
					Kind:    domain.SyncEventBaseline,
					Message: msgMeta("p1", "a@example.test", "One", now.Add(-time.Minute), "INBOX"),
				}},
				Done:            true,
				CompletedCursor: req.State,
			}, nil
		}
		return domain.SyncPageResult{Done: true, CompletedCursor: req.State}, nil
	})
	baselineNow(t, env, "mb")
	if !env.messages("mb")[domain.MessageID("mb", "p1")].Unread {
		t.Fatal("baseline message should start unread")
	}

	calls := 0
	setSyncHook(fp, func(_ context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		calls++
		if calls == 1 {
			if err := mutationgen.Bump(context.Background(), env.store, mb.ID); err != nil {
				t.Fatalf("Bump: %v", err)
			}
		}
		staleMsg := msgMeta("p1", "a@example.test", "One", now.Add(-time.Minute), "INBOX")
		staleMsg.Unread = false
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{{Kind: domain.SyncEventUpdate, Message: staleMsg}},
			Done:   true, CompletedCursor: json.RawMessage(`"b2"`),
		}, nil
	})

	env.clock.Advance(5 * time.Minute)
	report := env.runDue()
	if report.Failed != 1 || report.Started != 1 {
		t.Fatalf("stale run report = %+v, want one failed run", report)
	}
	st := env.inboxState("mb")
	if st.Cursor != `"b1"` {
		t.Fatalf("stale page advanced cursor to %q, want old b1", st.Cursor)
	}
	if st.LastError != "stale_generation" {
		t.Fatalf("last error = %q, want stale_generation", st.LastError)
	}
	if got := env.messages("mb")[domain.MessageID("mb", "p1")]; !got.Unread {
		t.Fatalf("stale page applied update: %+v", got)
	}

	// The short retry delay lets the same page run again from the old cursor.
	env.clock.Advance(2 * time.Second)
	report = env.runDue()
	if report.Succeeded != 1 || report.Failed != 0 {
		t.Fatalf("retry report = %+v, want success", report)
	}
	st = env.inboxState("mb")
	if st.Cursor != `"b2"` || st.LastError != "" || st.FailureCount != 0 {
		t.Fatalf("state after retry = %+v", st)
	}
	if got := env.messages("mb")[domain.MessageID("mb", "p1")]; got.Unread {
		t.Fatalf("fresh retry update not applied: %+v", got)
	}
}

func TestInboxFlagSnapshotStaleGenerationSkipsApplyAndVersion(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderIMAP), "imap.example.test")
	fp := env.providers.get("mb")
	now := env.clock.Now()
	setBoundary(fp, "b1")
	setSyncHook(fp, func(_ context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if req.Baseline {
			return domain.SyncPageResult{
				Events: []domain.SyncEvent{{
					Kind:    domain.SyncEventBaseline,
					Message: msgMeta("p1", "a@example.test", "One", now.Add(-time.Minute), "INBOX"),
				}},
				Done:            true,
				CompletedCursor: req.State,
			}, nil
		}
		return domain.SyncPageResult{Done: true, CompletedCursor: json.RawMessage(`"b2"`)}, nil
	})
	baselineNow(t, env, "mb")

	flagCalls := 0
	fp.mu.Lock()
	fp.flagSnapshotIfChanged = func(_ context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error) {
		flagCalls++
		if flagCalls == 1 {
			if err := mutationgen.Bump(context.Background(), env.store, "mb"); err != nil {
				t.Fatalf("Bump: %v", err)
			}
		}
		return domain.FolderFlagSnapshot{
			Flags: []domain.MessageFlagState{{ProviderID: "p1", Unread: false, Flagged: true}},
		}, "v1", true, nil
	}
	fp.mu.Unlock()

	env.trigger("mb")
	stored := env.messages("mb")[domain.MessageID("mb", "p1")]
	if !stored.Unread || stored.Flagged {
		t.Fatalf("stale flag snapshot overwrote message: %+v", stored)
	}
	if _, ok := env.store.data.meta["sync.flagversion.mb"]; ok {
		t.Fatalf("stale flag snapshot stored version %q", env.store.data.meta["sync.flagversion.mb"])
	}

	env.clock.Advance(5 * time.Minute)
	env.trigger("mb")
	stored = env.messages("mb")[domain.MessageID("mb", "p1")]
	if stored.Unread || !stored.Flagged {
		t.Fatalf("fresh flag snapshot not applied: %+v", stored)
	}
	if v := env.store.data.meta["sync.flagversion.mb"]; v != "v1" {
		t.Fatalf("stored flag version = %q, want v1", v)
	}
}

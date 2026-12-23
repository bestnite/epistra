package sync

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestInboxFlagSnapshotUpdatesWithoutNewUID(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderIMAP), "imap.example.test")
	fp := env.providers.get("mb")
	now := env.clock.Now()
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
		// No new UID: the incremental stream is empty and completes immediately.
		return domain.SyncPageResult{Done: true, CompletedCursor: req.State}, nil
	})
	baselineNow(t, env, "mb")
	stored := env.messages("mb")[domain.MessageID("mb", "p1")]
	if !stored.Unread {
		t.Fatalf("baseline message not unread: %+v", stored)
	}
	arrivalsBefore := len(env.store.data.arrivals)
	fp.mu.Lock()
	fp.flagSnapshot = domain.FolderFlagSnapshot{
		Flags:       []domain.MessageFlagState{{ProviderID: "p1", Unread: false, Flagged: true}},
		TotalCount:  1,
		UnreadCount: 0,
		CountsKnown: true,
	}
	fp.mu.Unlock()
	env.trigger("mb")
	stored = env.messages("mb")[domain.MessageID("mb", "p1")]
	if stored.Unread || !stored.Flagged {
		t.Fatalf("external flag change not applied: %+v", stored)
	}
	folders, err := env.store.Folders().ListFolders(context.Background(), "mb")
	if err != nil {
		t.Fatalf("ListFolders: %v", err)
	}
	if len(folders) != 1 || !folders[0].CountsKnown || folders[0].TotalCount != 1 || folders[0].UnreadCount != 0 {
		t.Fatalf("folder counts = %+v", folders)
	}
	if len(env.store.data.arrivals) != arrivalsBefore {
		t.Fatalf("flag-only sync created arrivals: before=%d after=%d", arrivalsBefore, len(env.store.data.arrivals))
	}
}

func TestInboxFlagSnapshotFailureDoesNotBlockCursor(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderIMAP), "imap.example.test")
	fp := env.providers.get("mb")
	now := env.clock.Now()
	setSyncHook(fp, func(_ context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if req.Baseline {
			return domain.SyncPageResult{
				Events: []domain.SyncEvent{{
					Kind:    domain.SyncEventBaseline,
					Message: msgMeta("p1", "a@example.test", "One", now.Add(-time.Minute), "INBOX"),
				}},
				Done:            true,
				CompletedCursor: json.RawMessage(`"b1"`),
			}, nil
		}
		return domain.SyncPageResult{Done: true, CompletedCursor: json.RawMessage(`"b2"`)}, nil
	})
	baselineNow(t, env, "mb")
	fp.mu.Lock()
	fp.flagSnapshotErr = errors.New("snapshot timeout")
	fp.mu.Unlock()
	env.trigger("mb")
	st := env.inboxState("mb")
	if st == nil || string(st.Cursor) != `"b2"` {
		t.Fatalf("cursor did not advance despite flag snapshot failure: %+v", st)
	}
	if env.messages("mb")[domain.MessageID("mb", "p1")].Unread != true {
		t.Fatal("failed snapshot mutated local flags")
	}
	// The next successful run applies the pending change.
	fp.mu.Lock()
	fp.flagSnapshotErr = nil
	fp.flagSnapshot = domain.FolderFlagSnapshot{
		Flags:       []domain.MessageFlagState{{ProviderID: "p1", Unread: false, Flagged: false}},
		TotalCount:  1,
		UnreadCount: 0,
		CountsKnown: true,
	}
	fp.mu.Unlock()
	env.trigger("mb")
	if env.messages("mb")[domain.MessageID("mb", "p1")].Unread {
		t.Fatal("flag snapshot was not retried")
	}
}

func TestInboxFlagSnapshotConditionalVersionSkipsAndReconcileForces(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderIMAP), "imap.example.test")
	fp := env.providers.get("mb")
	now := env.clock.Now()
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

	var calls []struct {
		since string
		force bool
	}
	fp.mu.Lock()
	fp.flagSnapshotIfChanged = func(_ context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error) {
		calls = append(calls, struct {
			since string
			force bool
		}{since, force})
		if folderID != "INBOX" {
			t.Fatalf("unexpected folder %q", folderID)
		}
		switch len(calls) {
		case 1:
			return domain.FolderFlagSnapshot{
				Flags:       []domain.MessageFlagState{{ProviderID: "p1", Unread: false, Flagged: true}},
				CountsKnown: true,
				TotalCount:  1,
				UnreadCount: 0,
			}, "v1", true, nil
		case 2:
			// Unchanged version: a stale snapshot must not be applied.
			return domain.FolderFlagSnapshot{
				Flags:       []domain.MessageFlagState{{ProviderID: "p1", Unread: true, Flagged: false}},
				CountsKnown: true,
				TotalCount:  1,
				UnreadCount: 1,
			}, "v1", false, nil
		default:
			return domain.FolderFlagSnapshot{
				Flags:       []domain.MessageFlagState{{ProviderID: "p1", Unread: false, Flagged: false}},
				CountsKnown: true,
				TotalCount:  1,
				UnreadCount: 0,
			}, "v2", true, nil
		}
	}
	fp.mu.Unlock()

	env.trigger("mb")
	stored := env.messages("mb")[domain.MessageID("mb", "p1")]
	if stored.Unread || !stored.Flagged {
		t.Fatalf("first snapshot not applied: %+v", stored)
	}
	if v, ok := env.store.data.meta["sync.flagversion.mb"]; !ok || v != "v1" {
		t.Fatalf("stored flag version = %q ok=%v", v, ok)
	}

	env.clock.Advance(6 * time.Minute)
	env.trigger("mb")
	stored = env.messages("mb")[domain.MessageID("mb", "p1")]
	if stored.Unread || !stored.Flagged {
		t.Fatalf("unchanged version overwrote flags: %+v", stored)
	}

	env.clock.Advance(61 * time.Minute)
	env.trigger("mb")
	stored = env.messages("mb")[domain.MessageID("mb", "p1")]
	if stored.Unread || stored.Flagged {
		t.Fatalf("reconcile snapshot not applied: %+v", stored)
	}
	if v := env.store.data.meta["sync.flagversion.mb"]; v != "v2" {
		t.Fatalf("updated flag version = %q", v)
	}
	if len(calls) != 3 {
		t.Fatalf("flag snapshot calls = %+v", calls)
	}
	if calls[0].since != "" || !calls[0].force {
		t.Fatalf("first call = %+v, want empty version and forced reconcile", calls[0])
	}
	if calls[1].since != "v1" || calls[1].force {
		t.Fatalf("second call = %+v, want v1 and no force", calls[1])
	}
	if calls[2].since != "v1" || !calls[2].force {
		t.Fatalf("third call = %+v, want v1 and forced reconcile", calls[2])
	}
}

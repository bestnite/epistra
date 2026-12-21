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

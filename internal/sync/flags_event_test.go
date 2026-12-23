package sync

import (
	"context"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
)

func drainBrokerEvents(ch <-chan events.Event) []events.Event {
	var out []events.Event
	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func messagesChangedEvents(got []events.Event, mailboxID string) []events.Event {
	var out []events.Event
	for _, ev := range got {
		if ev.Kind == "mailbox-changed" && ev.Data["reason"] == "messages-changed" {
			if ev.Data["mailboxId"] != mailboxID {
				continue
			}
			out = append(out, ev)
		}
	}
	return out
}

func TestInboxFlagSnapshotEmitsMessagesChangedOnce(t *testing.T) {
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
	changes, stop := env.broker.Subscribe()
	defer stop()

	fp.mu.Lock()
	fp.flagSnapshot = domain.FolderFlagSnapshot{
		Flags:       []domain.MessageFlagState{{ProviderID: "p1", Unread: false, Flagged: true}},
		TotalCount:  1,
		UnreadCount: 0,
		CountsKnown: true,
	}
	fp.mu.Unlock()

	env.trigger("mb")
	stored := env.messages("mb")[domain.MessageID("mb", "p1")]
	if stored.Unread || !stored.Flagged {
		t.Fatalf("external flag change not applied: %+v", stored)
	}
	changed := messagesChangedEvents(drainBrokerEvents(changes), "mb")
	if len(changed) != 1 {
		t.Fatalf("messages-changed events = %+v, want exactly one", changed)
	}
	if len(changed[0].Data) != 2 || changed[0].Data["mailboxId"] != "mb" || changed[0].Data["reason"] != "messages-changed" {
		t.Fatalf("messages-changed data = %+v", changed[0].Data)
	}

	// A snapshot that matches local state must not emit another event.
	env.clock.Advance(time.Minute)
	env.trigger("mb")
	if got := messagesChangedEvents(drainBrokerEvents(changes), "mb"); len(got) != 0 {
		t.Fatalf("unchanged flag snapshot emitted messages-changed: %+v", got)
	}
}

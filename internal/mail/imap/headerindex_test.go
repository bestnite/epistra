package imap

import (
	"context"
	"testing"

	"github.com/emersion/go-imap/v2"

	"mail/internal/domain"
)

func TestReconcileHeaderIndexDetectsFlagChangeAndRemoval(t *testing.T) {
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 700)
	uid1 := b.addMessage("INBOX", testMsgSpec{Subject: "one", FromEmail: "a@example.org"})
	uid2 := b.addMessage("INBOX", testMsgSpec{Subject: "two", FromEmail: "b@example.org"})
	srv := startTestIMAPServer(t, b, "tls", false)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	ctx := context.Background()
	page, err := p.ListFolderPage(ctx, "INBOX", "", 10)
	if err != nil || len(page.Messages) != 2 {
		t.Fatalf("ListFolderPage: %+v err=%v", page, err)
	}
	b.mu.Lock()
	box := b.boxes["INBOX"]
	kept := box.msgs[:0]
	for _, msg := range box.msgs {
		switch msg.uid {
		case uid1:
			msg.flags = append(msg.flags, imap.FlagSeen)
			kept = append(kept, msg)
		case uid2:
			// vanished from the server
		default:
			kept = append(kept, msg)
		}
	}
	box.msgs = kept
	b.mu.Unlock()
	adapter := p.(*adapter)
	res, err := adapter.ReconcileHeaderIndex(ctx, "INBOX", page.Messages)
	if err != nil {
		t.Fatalf("ReconcileHeaderIndex: %v", err)
	}
	var updated, removed bool
	for _, ev := range res.Events {
		switch ev.Kind {
		case domain.SyncEventUpdate:
			if ev.Message != nil && ev.Message.Unread == false && ev.Message.Subject == "one" {
				updated = true
				if len(ev.Message.RawHeaders) == 0 {
					t.Fatalf("reconciled update missing raw headers")
				}
			}
		case domain.SyncEventRemove:
			if ev.ProviderID != "" && len(ev.FolderIDs) == 1 && ev.FolderIDs[0] == "INBOX" {
				removed = true
			}
		}
	}
	if !updated || !removed {
		t.Fatalf("reconcile events = %+v", res.Events)
	}
}

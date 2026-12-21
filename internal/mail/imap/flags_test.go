package imap

import (
	"context"
	"testing"

	"github.com/emersion/go-imap/v2"

	"mail/internal/domain"
)

func TestFolderFlagSnapshotReflectsExternalFlagChanges(t *testing.T) {
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 700)
	uid1 := b.addMessage("INBOX", testMsgSpec{Subject: "one", FromEmail: "a@example.org"})
	uid2 := b.addMessage("INBOX", testMsgSpec{Subject: "two", FromEmail: "b@example.org", Flags: []imap.Flag{imap.FlagSeen, imap.FlagFlagged}})
	srv := startTestIMAPServer(t, b, "tls", false)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	snapshotter, ok := p.(domain.FolderFlagSnapshotter)
	if !ok {
		t.Fatal("imap adapter does not implement FolderFlagSnapshotter")
	}
	ctx := context.Background()
	snapshot, err := snapshotter.FolderFlagSnapshot(ctx, "INBOX")
	if err != nil {
		t.Fatalf("FolderFlagSnapshot: %v", err)
	}
	if !snapshot.CountsKnown || snapshot.TotalCount != 2 || snapshot.UnreadCount != 1 {
		t.Fatalf("snapshot counts = %+v", snapshot)
	}
	if len(snapshot.Flags) != 2 {
		t.Fatalf("snapshot flags = %+v", snapshot.Flags)
	}
	want1 := encodeProviderID("INBOX", 700, uid1)
	want2 := encodeProviderID("INBOX", 700, uid2)
	got := map[string]domain.MessageFlagState{}
	for _, f := range snapshot.Flags {
		got[f.ProviderID] = f
	}
	if !got[want1].Unread || got[want1].Flagged {
		t.Fatalf("uid1 flags = %+v", got[want1])
	}
	if got[want2].Unread || !got[want2].Flagged {
		t.Fatalf("uid2 flags = %+v", got[want2])
	}

	// Another client marks uid1 as seen and flagged.
	b.mu.Lock()
	for _, msg := range b.boxes["INBOX"].msgs {
		if msg.uid == uid1 {
			msg.flags = append(msg.flags, imap.FlagSeen, imap.FlagFlagged)
		}
	}
	b.mu.Unlock()
	snapshot, err = snapshotter.FolderFlagSnapshot(ctx, "INBOX")
	if err != nil {
		t.Fatalf("second FolderFlagSnapshot: %v", err)
	}
	got = map[string]domain.MessageFlagState{}
	for _, f := range snapshot.Flags {
		got[f.ProviderID] = f
	}
	if got[want1].Unread || !got[want1].Flagged {
		t.Fatalf("external flag change not reflected: %+v", got[want1])
	}
	if snapshot.TotalCount != 2 || snapshot.UnreadCount != 0 {
		t.Fatalf("updated counts = %+v", snapshot)
	}
}

func TestFolderFlagSnapshotEmptyFolder(t *testing.T) {
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 701)
	srv := startTestIMAPServer(t, b, "tls", false)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	snapshot, err := p.(domain.FolderFlagSnapshotter).FolderFlagSnapshot(context.Background(), "INBOX")
	if err != nil {
		t.Fatalf("FolderFlagSnapshot: %v", err)
	}
	if !snapshot.CountsKnown || snapshot.TotalCount != 0 || snapshot.UnreadCount != 0 || len(snapshot.Flags) != 0 {
		t.Fatalf("empty snapshot = %+v", snapshot)
	}
}

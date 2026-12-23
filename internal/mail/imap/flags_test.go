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

func TestFolderFlagSnapshotIfChangedSkipsUnchangedAndDetectsFlagChanges(t *testing.T) {
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 702)
	uid1 := b.addMessage("INBOX", testMsgSpec{Subject: "one", FromEmail: "a@example.org"})
	uid2 := b.addMessage("INBOX", testMsgSpec{Subject: "two", FromEmail: "b@example.org"})
	srv := startTestIMAPServer(t, b, "tls", false)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	ctx := context.Background()
	conditional, ok := p.(interface {
		FolderFlagSnapshotIfChanged(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error)
	})
	if !ok {
		t.Fatal("imap adapter does not implement conditional flag snapshot")
	}

	search0, fetch0 := b.commandCounts()
	snapshot, version, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", "", false)
	if err != nil || !changed || version == "" || len(snapshot.Flags) != 2 {
		t.Fatalf("first snapshot = %+v version=%q changed=%v err=%v", snapshot, version, changed, err)
	}
	if !snapshot.CountsKnown || snapshot.TotalCount != 2 || snapshot.UnreadCount != 2 {
		t.Fatalf("first snapshot counts = %+v", snapshot)
	}
	search1, fetch1 := b.commandCounts()
	if search1 <= search0 || fetch1 <= fetch0 {
		t.Fatalf("first call did not scan flags: search=%d fetch=%d", search1-search0, fetch1-fetch0)
	}

	// Unchanged folder: the lightweight version check runs no flag FETCH.
	snapshot, version2, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version, false)
	if err != nil || changed || version2 != version || len(snapshot.Flags) != 0 {
		t.Fatalf("unchanged snapshot = %+v version=%q changed=%v err=%v", snapshot, version2, changed, err)
	}
	search2, fetch2 := b.commandCounts()
	if search2-search1 != 2 || fetch2-fetch1 != 0 {
		t.Fatalf("unchanged call commands search=%d fetch=%d, want search=2 fetch=0", search2-search1, fetch2-fetch1)
	}

	// Star-only change without changing unread count must still be detected.
	b.mu.Lock()
	for _, msg := range b.boxes["INBOX"].msgs {
		if msg.uid == uid1 {
			msg.flags = append(msg.flags, imap.FlagFlagged)
		}
	}
	b.mu.Unlock()
	snapshot, version3, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version, false)
	if err != nil || !changed || version3 == version {
		t.Fatalf("star change snapshot changed=%v version=%q err=%v", changed, version3, err)
	}
	got := map[string]domain.MessageFlagState{}
	for _, f := range snapshot.Flags {
		got[f.ProviderID] = f
	}
	if !got[encodeProviderID("INBOX", 702, uid1)].Unread || !got[encodeProviderID("INBOX", 702, uid1)].Flagged {
		t.Fatalf("star change not reflected: %+v", got[encodeProviderID("INBOX", 702, uid1)])
	}

	// Read-only change is detected on the next version check.
	b.mu.Lock()
	for _, msg := range b.boxes["INBOX"].msgs {
		if msg.uid == uid2 {
			msg.flags = append(msg.flags, imap.FlagSeen)
		}
	}
	b.mu.Unlock()
	snapshot, version4, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version3, false)
	if err != nil || !changed || version4 == version3 {
		t.Fatalf("read change snapshot changed=%v version=%q err=%v", changed, version4, err)
	}
	if snapshot.UnreadCount != 1 || snapshot.TotalCount != 2 {
		t.Fatalf("read change counts = %+v", snapshot)
	}

	// Force rescans even when the version matches.
	_, _, changed, err = conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version4, true)
	if err != nil || !changed {
		t.Fatalf("forced snapshot changed=%v err=%v", changed, err)
	}
}

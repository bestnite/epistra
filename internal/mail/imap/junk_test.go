package imap

import (
	"context"
	"testing"

	"mail/internal/domain"
)

func TestJunkNotJunkMovesAndCapability(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 910)
	b.addMailbox("Junk", 911)
	b.addMessage("INBOX", testMsgSpec{Subject: "spam candidate", FromEmail: "a@example.org"})
	srv := startTestIMAPServer(t, b, "tls", true)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()

	caps, err := p.Capabilities(ctx)
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if !caps.Junk {
		t.Fatalf("Junk capability = false, caps = %+v", caps)
	}
	page, err := p.ListFolderPage(ctx, "INBOX", "", 10)
	if err != nil || len(page.Messages) != 1 {
		t.Fatalf("list INBOX err=%v page=%+v", err, page)
	}
	pid := page.Messages[0].ProviderID

	if err := p.Mutate(ctx, pid, domain.Mutation{Op: "junk"}); err != nil {
		t.Fatalf("junk: %v", err)
	}
	if len(b.mailboxMessages("INBOX")) != 0 || len(b.mailboxMessages("Junk")) != 1 {
		t.Fatalf("junk move did not relocate message")
	}
	junkPage, err := p.ListFolderPage(ctx, "Junk", "", 10)
	if err != nil || len(junkPage.Messages) != 1 {
		t.Fatalf("list Junk err=%v page=%+v", err, junkPage)
	}
	if err := p.Mutate(ctx, junkPage.Messages[0].ProviderID, domain.Mutation{Op: "not_junk"}); err != nil {
		t.Fatalf("not_junk: %v", err)
	}
	if len(b.mailboxMessages("Junk")) != 0 || len(b.mailboxMessages("INBOX")) != 1 {
		t.Fatalf("not_junk move did not return message to INBOX")
	}
	_, _, _, expunges, copies, moves := b.counters()
	if expunges != 0 || copies != 0 || moves != 2 {
		t.Fatalf("counters expunges=%d copies=%d moves=%d", expunges, copies, moves)
	}
}

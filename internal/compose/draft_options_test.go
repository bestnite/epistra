package compose

import (
	"context"
	"errors"
	"net/mail"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func countRawHeader(raw, name string) int {
	head := raw
	if i := strings.Index(raw, "\r\n\r\n"); i >= 0 {
		head = raw[:i]
	}
	count := 0
	prefix := strings.ToLower(name) + ":"
	for _, line := range strings.Split(head, "\r\n") {
		if strings.HasPrefix(strings.ToLower(line), prefix) {
			count++
		}
	}
	return count
}

func TestDraftOptionsRoundTrip(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:      "mb1",
		Mode:           ModePlain,
		Subject:        "opts",
		To:             []domain.Address{{Email: "alice@example.com"}},
		BodyText:       "hi",
		FromName:       "  Alice Sender  ",
		FromEmail:      "  sender@Example.COM  ",
		Priority:       " HIGH ",
		RequestReceipt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.FromName != "Alice Sender" || d.FromEmail != "sender@example.com" || d.Priority != "high" || !d.RequestReceipt {
		t.Fatalf("created options = %+v", d)
	}

	got, _, err := env.svc.GetDraft(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.FromName != "Alice Sender" || got.FromEmail != "sender@example.com" || got.Priority != "high" || !got.RequestReceipt {
		t.Fatalf("stored options = %+v", got)
	}

	list, err := env.svc.ListDrafts(ctx, "mb1")
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	if list[0].FromName != "Alice Sender" || list[0].FromEmail != "sender@example.com" || list[0].Priority != "high" || !list[0].RequestReceipt {
		t.Fatalf("listed options = %+v", list[0])
	}

	dup, err := env.svc.DuplicateDraft(ctx, d.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if dup.ID == d.ID || dup.Version != 1 || dup.FromName != "Alice Sender" || dup.FromEmail != "sender@example.com" || dup.Priority != "high" || !dup.RequestReceipt {
		t.Fatalf("duplicated options = %+v", dup)
	}

	env.advance(time.Minute)
	updated, err := env.svc.UpdateDraft(ctx, d.ID, 1, DraftInput{
		MailboxID:      "mb1",
		Mode:           ModePlain,
		Subject:        "opts updated",
		To:             []domain.Address{{Email: "alice@example.com"}},
		BodyText:       "v2",
		FromName:       "Bob Sender",
		FromEmail:      "bob@Other.Example",
		Priority:       "low",
		RequestReceipt: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Version != 2 || updated.FromName != "Bob Sender" || updated.FromEmail != "bob@other.example" || updated.Priority != "low" || updated.RequestReceipt {
		t.Fatalf("updated options = %+v", updated)
	}
	got, _, err = env.svc.GetDraft(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.FromName != "Bob Sender" || got.FromEmail != "bob@other.example" || got.Priority != "low" || got.RequestReceipt {
		t.Fatalf("persisted updated options = %+v", got)
	}

	env.advance(time.Minute)
	cleared, err := env.svc.UpdateDraft(ctx, d.ID, 2, DraftInput{
		MailboxID:      "mb1",
		Mode:           ModePlain,
		BodyText:       "v3",
		FromName:       " ",
		FromEmail:      "",
		Priority:       "",
		RequestReceipt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cleared.Version != 3 || cleared.FromName != "" || cleared.FromEmail != "" || cleared.Priority != "" || !cleared.RequestReceipt {
		t.Fatalf("cleared options = %+v", cleared)
	}
}

func TestDraftOptionsValidation(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	cases := []struct {
		name   string
		mutate func(*DraftInput)
		field  string
	}{
		{"fromEmail invalid", func(in *DraftInput) { in.FromEmail = "not-an-address" }, "fromEmail"},
		{"fromEmail display name", func(in *DraftInput) { in.FromEmail = "Alice <alice@example.com>" }, "fromEmail"},
		{"fromEmail injection", func(in *DraftInput) { in.FromEmail = "alice@example.com\r\nBcc: evil@example.com" }, "fromEmail"},
		{"fromName injection", func(in *DraftInput) { in.FromName = "Alice\r\nBcc: evil@example.com" }, "fromName"},
		{"fromName NUL", func(in *DraftInput) { in.FromName = "Alice\x00" }, "fromName"},
		{"priority invalid", func(in *DraftInput) { in.Priority = "urgent" }, "priority"},
		{"priority numeric", func(in *DraftInput) { in.Priority = "1" }, "priority"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := DraftInput{
				MailboxID: "mb1",
				Mode:      ModePlain,
				Subject:   "validation",
				To:        []domain.Address{{Email: "alice@example.com"}},
				BodyText:  "body",
			}
			tc.mutate(&in)
			_, err := env.svc.CreateDraft(ctx, in)
			if !errors.Is(err, domain.ErrInvalid) {
				t.Fatalf("err = %v, want domain.ErrInvalid", err)
			}
			if findFieldError(t, err, tc.field) == nil {
				t.Fatalf("missing field error for %s: %v", tc.field, err)
			}
		})
	}

	// Validation errors aggregate across all option fields.
	_, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Mode:      ModePlain,
		BodyText:  "body",
		FromName:  "Bad\r\nName",
		FromEmail: "not-an-address",
		Priority:  "urgent",
	})
	for _, field := range []string{"fromName", "fromEmail", "priority"} {
		if findFieldError(t, err, field) == nil {
			t.Fatalf("missing aggregated field error %s: %v", field, err)
		}
	}

	// Allowed priorities normalize, and empty means normal/drop-inherit.
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"", ""},
		{"normal", "normal"},
		{"high", "high"},
		{" LOW ", "low"},
	} {
		d, err := env.svc.CreateDraft(ctx, DraftInput{
			MailboxID: "mb1",
			Mode:      ModePlain,
			BodyText:  "body",
			Priority:  tc.in,
		})
		if err != nil {
			t.Fatalf("priority %q rejected: %v", tc.in, err)
		}
		if d.Priority != tc.want {
			t.Fatalf("priority %q stored as %q, want %q", tc.in, d.Priority, tc.want)
		}
	}

	// Each sender override may be supplied on its own.
	nameOnly, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModePlain, BodyText: "x", FromName: "Only Name"})
	if err != nil || nameOnly.FromName != "Only Name" || nameOnly.FromEmail != "" {
		t.Fatalf("name-only draft = %+v err=%v", nameOnly, err)
	}
	emailOnly, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModePlain, BodyText: "x", FromEmail: "only@example.com"})
	if err != nil || emailOnly.FromName != "" || emailOnly.FromEmail != "only@example.com" {
		t.Fatalf("email-only draft = %+v err=%v", emailOnly, err)
	}

	// A rejected update must leave the persisted draft unchanged.
	base, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Mode:      ModePlain,
		BodyText:  "x",
		FromName:  "Keep Name",
		FromEmail: "keep@example.com",
		Priority:  "low",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.svc.UpdateDraft(ctx, base.ID, 1, DraftInput{
		MailboxID: "mb1",
		Mode:      ModePlain,
		BodyText:  "x",
		FromEmail: "bad address",
	})
	if findFieldError(t, err, "fromEmail") == nil {
		t.Fatalf("update invalid fromEmail err = %v", err)
	}
	after, _, err := env.svc.GetDraft(ctx, base.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Version != 1 || after.FromName != "Keep Name" || after.FromEmail != "keep@example.com" || after.Priority != "low" {
		t.Fatalf("rejected update mutated draft: %+v", after)
	}
}

func TestMIMEFromOptionsHeaders(t *testing.T) {
	env := newTestEnv(t)
	mb := env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	baseTo := []domain.Address{{Name: "Alice", Email: "alice@example.com"}}

	build := func(t *testing.T, in DraftInput) *builtMessage {
		t.Helper()
		d, err := env.svc.CreateDraft(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		built, err := env.svc.buildOutgoingMessage(ctx, mb, d, env.now)
		if err != nil {
			t.Fatal(err)
		}
		return built
	}

	t.Run("custom from high priority receipt", func(t *testing.T) {
		built := build(t, DraftInput{
			MailboxID:      "mb1",
			Mode:           ModePlain,
			Subject:        "options",
			To:             baseTo,
			Cc:             []domain.Address{{Email: "cc@example.com"}},
			Bcc:            []domain.Address{{Email: "secret-bcc@example.com"}},
			BodyText:       "hello",
			ReplyTo:        "reply@example.org",
			FromName:       "Custom Sender",
			FromEmail:      "custom@Sender.Example",
			Priority:       "high",
			RequestReceipt: true,
		})
		raw := built.frozen.Raw
		rawStr := string(raw)

		fromRaw := findHeaderRaw(t, raw, "From")
		fromAddr, err := mail.ParseAddress(fromRaw)
		if err != nil {
			t.Fatalf("parse From %q: %v", fromRaw, err)
		}
		if fromAddr.Name != "Custom Sender" || fromAddr.Address != "custom@sender.example" {
			t.Fatalf("From = %+v", fromAddr)
		}
		if built.frozen.From != (domain.Address{Name: "Custom Sender", Email: "custom@sender.example"}) {
			t.Fatalf("frozen From = %+v", built.frozen.From)
		}
		if got := built.frozen.Outgoing().From; got != built.frozen.From {
			t.Fatalf("Outgoing From = %+v, want %+v", got, built.frozen.From)
		}
		if !strings.HasSuffix(built.frozen.MessageID, "@sender.example>") {
			t.Fatalf("Message-ID = %q, want effective From domain", built.frozen.MessageID)
		}
		if got := findHeaderRaw(t, raw, "X-Priority"); got != "1 (Highest)" {
			t.Fatalf("X-Priority = %q", got)
		}
		if got := findHeaderRaw(t, raw, "Importance"); got != "High" {
			t.Fatalf("Importance = %q", got)
		}
		if n := countRawHeader(rawStr, "Disposition-Notification-To"); n != 1 {
			t.Fatalf("Disposition-Notification-To headers = %d, want 1", n)
		}
		dntRaw := findHeaderRaw(t, raw, "Disposition-Notification-To")
		dntAddr, err := mail.ParseAddress(dntRaw)
		if err != nil {
			t.Fatalf("parse receipt target %q: %v", dntRaw, err)
		}
		if dntAddr.Address != "custom@sender.example" {
			t.Fatalf("receipt target = %+v", dntAddr)
		}
		if got := findHeaderRaw(t, raw, "Reply-To"); got != "<reply@example.org>" {
			t.Fatalf("Reply-To = %q", got)
		}
		if rawContainsHeader(rawStr, "Bcc") || strings.Contains(rawStr, "secret-bcc@example.com") {
			t.Fatal("Bcc leaked into raw headers")
		}
		if len(built.frozen.Bcc) != 1 || built.frozen.Bcc[0].Email != "secret-bcc@example.com" {
			t.Fatalf("frozen Bcc = %+v", built.frozen.Bcc)
		}
	})

	t.Run("default sender fallback and normal priority", func(t *testing.T) {
		for _, priority := range []string{"", "normal"} {
			built := build(t, DraftInput{
				MailboxID: "mb1",
				Mode:      ModePlain,
				Subject:   "fallback",
				To:        baseTo,
				BodyText:  "hello",
				Priority:  priority,
			})
			raw := built.frozen.Raw
			fromAddr, err := mail.ParseAddress(findHeaderRaw(t, raw, "From"))
			if err != nil {
				t.Fatal(err)
			}
			if fromAddr.Name != "Me" || fromAddr.Address != "me@example.org" {
				t.Fatalf("priority %q From = %+v", priority, fromAddr)
			}
			if built.frozen.From != (domain.Address{Name: "Me", Email: "me@example.org"}) {
				t.Fatalf("priority %q frozen From = %+v", priority, built.frozen.From)
			}
			if !strings.HasSuffix(built.frozen.MessageID, "@example.org>") {
				t.Fatalf("priority %q Message-ID = %q", priority, built.frozen.MessageID)
			}
			rawStr := string(raw)
			if rawContainsHeader(rawStr, "X-Priority") || rawContainsHeader(rawStr, "Importance") || rawContainsHeader(rawStr, "Disposition-Notification-To") {
				t.Fatalf("priority %q unexpectedly added option headers", priority)
			}
		}
	})

	t.Run("from name only override", func(t *testing.T) {
		built := build(t, DraftInput{
			MailboxID: "mb1",
			Mode:      ModePlain,
			Subject:   "name only",
			To:        baseTo,
			BodyText:  "hello",
			FromName:  "Alias Name",
		})
		fromAddr, err := mail.ParseAddress(findHeaderRaw(t, built.frozen.Raw, "From"))
		if err != nil {
			t.Fatal(err)
		}
		if fromAddr.Name != "Alias Name" || fromAddr.Address != "me@example.org" {
			t.Fatalf("From = %+v", fromAddr)
		}
		if !strings.HasSuffix(built.frozen.MessageID, "@example.org>") {
			t.Fatalf("Message-ID = %q", built.frozen.MessageID)
		}
	})

	t.Run("from email only override", func(t *testing.T) {
		built := build(t, DraftInput{
			MailboxID: "mb1",
			Mode:      ModePlain,
			Subject:   "email only",
			To:        baseTo,
			BodyText:  "hello",
			FromEmail: "other@Alias.Example",
		})
		fromAddr, err := mail.ParseAddress(findHeaderRaw(t, built.frozen.Raw, "From"))
		if err != nil {
			t.Fatal(err)
		}
		if fromAddr.Name != "Me" || fromAddr.Address != "other@alias.example" {
			t.Fatalf("From = %+v", fromAddr)
		}
		if !strings.HasSuffix(built.frozen.MessageID, "@alias.example>") {
			t.Fatalf("Message-ID = %q, want alias domain", built.frozen.MessageID)
		}
	})

	t.Run("low priority", func(t *testing.T) {
		built := build(t, DraftInput{
			MailboxID: "mb1",
			Mode:      ModePlain,
			Subject:   "low",
			To:        baseTo,
			BodyText:  "hello",
			Priority:  "low",
		})
		raw := built.frozen.Raw
		if got := findHeaderRaw(t, raw, "X-Priority"); got != "5 (Lowest)" {
			t.Fatalf("X-Priority = %q", got)
		}
		if got := findHeaderRaw(t, raw, "Importance"); got != "Low" {
			t.Fatalf("Importance = %q", got)
		}
		if rawContainsHeader(string(raw), "Disposition-Notification-To") {
			t.Fatal("receipt header added without RequestReceipt")
		}
	})
}

func TestSendValidationRejectsInvalidDraftOptions(t *testing.T) {
	env := newTestEnv(t)
	mb := env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	p := &fakeProvider{sendFn: func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
		return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "prov_options"}, nil
	}}
	env.providers.set("mb1", p)

	cases := []struct {
		name   string
		field  string
		mutate func(*domain.Draft)
	}{
		{"fromEmail injection", "fromEmail", func(d *domain.Draft) { d.FromEmail = "evil@example.com\r\nBcc: x@example.com" }},
		{"fromName injection", "fromName", func(d *domain.Draft) { d.FromName = "Evil\r\nBcc: x@example.com" }},
		{"fromEmail invalid", "fromEmail", func(d *domain.Draft) { d.FromEmail = "not-an-address" }},
		{"priority invalid", "priority", func(d *domain.Draft) { d.Priority = "urgent" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newSimpleDraft(t, env, "mb1", false)
			cur, err := env.store.Drafts().GetDraft(ctx, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(cur)
			if err := env.store.Drafts().UpdateDraft(ctx, cur, 1); err != nil {
				t.Fatal(err)
			}
			_, err = env.svc.SendDraft(ctx, d.ID, 1, "invalid-"+strings.ReplaceAll(tc.name, " ", "-"))
			if !errors.Is(err, domain.ErrInvalid) {
				t.Fatalf("err = %v, want domain.ErrInvalid", err)
			}
			if findFieldError(t, err, tc.field) == nil {
				t.Fatalf("missing field %s error: %v", tc.field, err)
			}
		})
	}
	if len(p.sends()) != 0 {
		t.Fatalf("invalid drafts reached provider: %d sends", len(p.sends()))
	}

	// The MIME builder itself refuses invalid options even when called directly.
	valid, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Mode:      ModePlain,
		Subject:   "direct",
		To:        []domain.Address{{Email: "alice@example.com"}},
		BodyText:  "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	bad := *valid
	bad.FromEmail = "bad\r\n@example.com"
	if _, err := env.svc.buildOutgoingMessage(ctx, mb, &bad, env.now); findFieldError(t, err, "fromEmail") == nil {
		t.Fatalf("direct builder fromEmail err = %v", err)
	}
	bad = *valid
	bad.FromName = "Bad\r\nName"
	if _, err := env.svc.buildOutgoingMessage(ctx, mb, &bad, env.now); findFieldError(t, err, "fromName") == nil {
		t.Fatalf("direct builder fromName err = %v", err)
	}
	bad = *valid
	bad.Priority = "urgent"
	if _, err := env.svc.buildOutgoingMessage(ctx, mb, &bad, env.now); findFieldError(t, err, "priority") == nil {
		t.Fatalf("direct builder priority err = %v", err)
	}

	// End-to-end send uses the effective From as the envelope sender and in MIME.
	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:      "mb1",
		Mode:           ModePlain,
		Subject:        "valid options",
		To:             []domain.Address{{Email: "alice@example.com"}},
		BodyText:       "hello",
		FromName:       "Custom Sender",
		FromEmail:      "sender@custom.example",
		Priority:       "high",
		RequestReceipt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := env.svc.SendDraft(ctx, d.ID, 1, "valid-options")
	if err != nil {
		t.Fatal(err)
	}
	if attempt.Status != AttemptAccepted || len(p.sends()) != 1 {
		t.Fatalf("attempt = %+v sends=%d", attempt, len(p.sends()))
	}
	sent := p.sends()[0].msg
	if sent.From != (domain.Address{Name: "Custom Sender", Email: "sender@custom.example"}) {
		t.Fatalf("envelope From = %+v", sent.From)
	}
	rawStr := string(sent.Raw)
	if got := findHeaderRaw(t, sent.Raw, "From"); got != "Custom Sender <sender@custom.example>" {
		t.Fatalf("From header = %q", got)
	}
	if !rawContainsHeader(rawStr, "X-Priority") || !rawContainsHeader(rawStr, "Importance") || countRawHeader(rawStr, "Disposition-Notification-To") != 1 {
		t.Fatalf("sent option headers missing:\n%s", rawStr)
	}
}

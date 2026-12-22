package store

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestSQLiteUpgradeV6ToCurrentAddsMessageHeaders(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "mail-v6.db")
	st, err := OpenSQLite(ctx, path, 1)
	noErr(t, err)
	legacy := st.(*Store)
	for _, m := range migrations {
		if m.Version > 6 {
			break
		}
		for _, stmt := range m.Statements {
			_, err = legacy.db.ExecContext(ctx, stmt)
			noErr(t, err)
		}
	}
	_, err = legacy.db.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`)
	noErr(t, err)
	for v := int64(1); v <= 6; v++ {
		_, err = legacy.db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, v, ms(time.Now()))
		noErr(t, err)
	}
	_, err = legacy.db.ExecContext(ctx, `INSERT INTO meta ("key", value) VALUES ('schema_version', '6')`)
	noErr(t, err)
	noErr(t, legacy.Close())

	reopened, err := OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s := reopened.(*Store)
	t.Cleanup(func() { _ = s.Close() })
	noErr(t, s.Migrate(ctx))
	noErr(t, s.Migrate(ctx))
	version, err := s.Meta().Get(ctx, "schema_version")
	noErr(t, err)
	if version != fmt.Sprintf("%d", SchemaVersion) {
		t.Fatalf("schema_version = %q, want %d", version, SchemaVersion)
	}
	var table string
	noErr(t, s.queryRow(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='message_headers'`).Scan(&table))
	if table != "message_headers" {
		t.Fatalf("message_headers table = %q", table)
	}
}

func TestMessageHeadersUpsertTruncateAndCascade(t *testing.T) {
	s := openTestSQLite(t)
	ctx := testCtx(t)
	raw := []byte("From: a@example.com\r\nSubject: hello\r\nX-Extra: value\r\n\r\n")
	m := domain.MessageMeta{
		MailboxID: "mb_h", ProviderID: "p1", Subject: "hello",
		FromAddress: "a@example.com", ReceivedAt: at(1), CachedAt: at(1),
		RawHeaders: raw,
	}
	noErr(t, s.Messages().UpsertMessage(ctx, &m))
	got, truncated, err := s.GetMessageHeaders(ctx, m.ID)
	noErr(t, err)
	if truncated || !bytes.Equal(got, raw) {
		t.Fatalf("stored headers = %q truncated=%v", got, truncated)
	}
	// A later metadata-only upsert (for example an incremental flag update)
	// must not erase previously stored headers.
	noErr(t, s.Messages().UpdateFlags(ctx, m.ID, false, true))
	noErr(t, s.Messages().UpsertMessage(ctx, &domain.MessageMeta{
		ID: m.ID, MailboxID: "mb_h", ProviderID: "p1", ReceivedAt: at(1), CachedAt: at(2), Flagged: true,
	}))
	got, truncated, err = s.GetMessageHeaders(ctx, m.ID)
	noErr(t, err)
	if truncated || !bytes.Equal(got, raw) {
		t.Fatalf("headers after metadata upsert = %q truncated=%v", got, truncated)
	}
	if err := s.UpdateMessageHeaders(ctx, m.ID, []byte("Should: not overwrite\r\n\r\n")); err != nil {
		t.Fatalf("UpdateMessageHeaders existing: %v", err)
	}
	got, _, _ = s.GetMessageHeaders(ctx, m.ID)
	if !bytes.Equal(got, raw) {
		t.Fatalf("non-truncated headers overwritten: %q", got)
	}
	// Oversized header blocks are capped and flagged.
	big := []byte("X-Big: " + strings.Repeat("a", maxStoredHeaderBytes+10) + "\r\n\r\n")
	m.RawHeaders = big
	noErr(t, s.Messages().UpsertMessage(ctx, &m))
	got, truncated, err = s.GetMessageHeaders(ctx, m.ID)
	noErr(t, err)
	if !truncated || len(got) != maxStoredHeaderBytes {
		t.Fatalf("big headers len=%d truncated=%v", len(got), truncated)
	}
	filled := []byte("From: full@example.com\r\nSubject: restored\r\n\r\n")
	noErr(t, s.UpdateMessageHeaders(ctx, m.ID, filled))
	got, truncated, err = s.GetMessageHeaders(ctx, m.ID)
	noErr(t, err)
	if truncated || !bytes.Equal(got, filled) {
		t.Fatalf("truncated headers not backfilled: %q truncated=%v", got, truncated)
	}
	noErr(t, s.Messages().DeleteMessage(ctx, m.ID))
	_, _, err = s.GetMessageHeaders(ctx, m.ID)
	wantNotFound(t, err)
}

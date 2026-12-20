package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// TestSQLiteUpgradeV1ToV2DraftOptions builds a v1 database by hand, runs the
// upgrade, and checks that legacy rows receive the new defaults and can store
// the new draft option fields.
func TestSQLiteUpgradeV1ToV2DraftOptions(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "mail-v1.db")

	st, err := OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s := st.(*Store)
	for _, stmt := range baseSchema {
		_, err = s.db.ExecContext(ctx, stmt)
		noErr(t, err)
	}
	for _, stmt := range indexSchema {
		_, err = s.db.ExecContext(ctx, stmt)
		noErr(t, err)
	}
	_, err = s.db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version BIGINT PRIMARY KEY,
		applied_at BIGINT NOT NULL
	)`)
	noErr(t, err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (1, ?)`, ms(time.Now()))
	noErr(t, err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO meta ("key", value) VALUES ('schema_version', '1')`)
	noErr(t, err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO drafts (
		id, mailbox_id, version, mode, subject, to_json, cc_json, bcc_json,
		reply_to, in_reply_to, "references", body_html, body_text, quote_html,
		quote_text, inline_upload_ids_json, attachment_ids_json, status,
		signature_auto, unsubscribe_draft, created_at, updated_at
	) VALUES ('dr_legacy', 'mb1', 1, 'plain', 'legacy', '[]', '[]', '[]',
		'', '', '', '', 'legacy body', '', '', '[]', '[]', 'draft', 0, 0, ?, ?)`,
		ms(time.Unix(10, 0)), ms(time.Unix(11, 0)))
	noErr(t, err)
	noErr(t, s.Close())

	st, err = OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s = st.(*Store)
	t.Cleanup(func() { _ = s.Close() })
	noErr(t, s.Migrate(ctx))
	noErr(t, s.Migrate(ctx))

	version, err := s.Meta().Get(ctx, "schema_version")
	noErr(t, err)
	if version != fmt.Sprintf("%d", SchemaVersion) {
		t.Fatalf("schema_version = %q, want %d", version, SchemaVersion)
	}

	legacy, err := s.Drafts().GetDraft(ctx, "dr_legacy")
	noErr(t, err)
	if legacy.Subject != "legacy" || legacy.BodyText != "legacy body" {
		t.Fatalf("legacy draft changed: %+v", legacy)
	}
	if legacy.FromName != "" || legacy.FromEmail != "" || legacy.Priority != "" || legacy.RequestReceipt {
		t.Fatalf("legacy draft new defaults wrong: %+v", legacy)
	}

	legacy.FromName = "Legacy Sender"
	legacy.FromEmail = "legacy@example.com"
	legacy.Priority = "high"
	legacy.RequestReceipt = true
	legacy.Version = 2
	legacy.UpdatedAt = time.Unix(12, 0).UTC()
	noErr(t, s.Drafts().UpdateDraft(ctx, legacy, 1))

	got, err := s.Drafts().GetDraft(ctx, "dr_legacy")
	noErr(t, err)
	if got.FromName != "Legacy Sender" || got.FromEmail != "legacy@example.com" || got.Priority != "high" || !got.RequestReceipt {
		t.Fatalf("upgraded draft options not stored: %+v", got)
	}
}

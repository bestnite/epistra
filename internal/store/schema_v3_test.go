package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"mail/internal/domain"
)

// TestSQLiteUpgradeV2ToV3DestinationClientID builds a v2 database by hand and
// verifies that the v3 migration adds destinations.client_id with an empty
// default for existing rows while new rows can store a browser client id.
func TestSQLiteUpgradeV2ToV3DestinationClientID(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "mail-v2.db")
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
	for _, stmt := range migrations[1].Statements {
		_, err = s.db.ExecContext(ctx, stmt)
		noErr(t, err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (1, ?)`, ms(time.Now()))
	noErr(t, err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (2, ?)`, ms(time.Now()))
	noErr(t, err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO meta ("key", value) VALUES ('schema_version', '2')`)
	noErr(t, err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO destinations (
		id, name, kind, enabled, privacy_max, endpoint, topic, priority, title_format,
		click_link, secret_ciphertext, fingerprint, created_at, updated_at
	) VALUES ('dst_legacy', 'Legacy', 'webhook', 1, 'generic', 'https://hook.example/x', 'topic', 3,
		'{subject}', 0, '', '', ?, ?)`, ms(time.Unix(10, 0)), ms(time.Unix(11, 0)))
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
	legacy, err := s.Destinations().GetDestination(ctx, "dst_legacy")
	noErr(t, err)
	if legacy.ClientID != "" {
		t.Fatalf("legacy client_id = %q, want empty", legacy.ClientID)
	}

	now := time.Unix(20, 0).UTC()
	dest := &domain.Destination{
		ID: "dst_push", Name: "Chrome", Kind: "webpush", Enabled: true,
		PrivacyMax: "generic", Endpoint: "https://push.example/x", ClientID: "browser-01234567",
		CreatedAt: now, UpdatedAt: now,
	}
	noErr(t, s.Destinations().CreateDestination(ctx, dest))
	got, err := s.Destinations().GetDestination(ctx, "dst_push")
	noErr(t, err)
	if got.ClientID != "browser-01234567" || got.Endpoint != "https://push.example/x" {
		t.Fatalf("created destination = %+v", got)
	}
}

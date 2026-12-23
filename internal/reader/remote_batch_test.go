package reader

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"mail/internal/domain"
	"mail/internal/settings"
)

const batchRemoteHTML = `<p><img src="https://cdn.example/a.png" alt="A"></p>` +
	`<p><img src="https://cdn.example/b.png" alt="B"></p>` +
	`<p><img src="https://static.example/c.png" alt="C"></p>` +
	`<p><img src="https://tracker.example/open?token=SECRET" alt="Pixel"></p>`

func (e *testEnv) grantOrigins(origins ...string) (*Detail, []RemoteGrantFailure) {
	e.t.Helper()
	d, failed, err := e.svc.GrantRemoteOrigins(context.Background(), "sess1", e.msgID, origins)
	if err != nil {
		e.t.Fatalf("GrantRemoteOrigins: %v", err)
	}
	return d, failed
}

func (e *testEnv) batchGrantCount(sessionID string) int {
	e.svc.mu.Lock()
	defer e.svc.mu.Unlock()
	return len(e.svc.grants[grantKey(sessionID, e.msgID)])
}

func (e *testEnv) batchResolveCount(typ, value string) int {
	e.settings.mu.Lock()
	defer e.settings.mu.Unlock()
	want := typ + "|" + value
	n := 0
	for _, r := range e.settings.resolves {
		if r == want {
			n++
		}
	}
	return n
}

func (e *testEnv) clearBatchResolves() {
	e.settings.mu.Lock()
	defer e.settings.mu.Unlock()
	e.settings.resolves = nil
}

func TestRemoteGrantOriginsBatchDeduplicatesAndGrants(t *testing.T) {
	e := newTestEnv(t, htmlMessage("", batchRemoteHTML), baseCaps())
	e.clearBatchResolves()

	d, failed := e.grantOrigins(
		"https://cdn.example",
		"https://cdn.example:443",
		"https://static.example",
		"https://cdn.example",
	)
	if len(failed) != 0 {
		t.Fatalf("unexpected failures: %+v", failed)
	}
	if len(d.Viewer.Remote.Images) != 4 {
		t.Fatalf("images = %+v", d.Viewer.Remote.Images)
	}
	for _, img := range d.Viewer.Remote.Images {
		switch img.Origin {
		case "https://cdn.example", "https://static.example":
			if img.Blocked || img.URL == "" || !strings.Contains(img.Reason, "one_time_grant") {
				t.Errorf("granted image = %+v", img)
			}
		case "https://tracker.example":
			if !img.Blocked || img.URL != "" || strings.Contains(img.Reason, "one_time_grant") {
				t.Errorf("unrelated image = %+v", img)
			}
		default:
			t.Errorf("unexpected image origin = %+v", img)
		}
	}
	grantedSites := map[string]bool{}
	for _, site := range d.Viewer.Remote.Sites {
		if site.OneTimeGranted {
			grantedSites[site.Origin] = true
		}
		if site.Origin == "https://tracker.example" && site.Decision != "block" {
			t.Errorf("tracker site changed: %+v", site)
		}
	}
	if !grantedSites["https://cdn.example"] || !grantedSites["https://static.example"] || grantedSites["https://tracker.example"] {
		t.Fatalf("granted sites = %+v", grantedSites)
	}

	// Duplicate origins normalize to one grant entry and one validation lookup.
	if got := e.batchGrantCount("sess1"); got != 2 {
		t.Errorf("grant entries = %d, want 2", got)
	}
	seen := map[string]bool{}
	for g, images := range e.svc.snapshotGrants("sess1", e.msgID) {
		if g.typ != "origin" || images != nil {
			t.Errorf("grant = %+v", g)
		}
		if seen[g.value] {
			t.Errorf("duplicate grant for %s", g.value)
		}
		seen[g.value] = true
	}
	// Validation and the refreshed Detail share one request snapshot, so each
	// unique requested origin is resolved once.
	if got := e.batchResolveCount("resource_origin", "https://cdn.example"); got != 1 {
		t.Errorf("cdn resolution lookups = %d, want 1", got)
	}
	if got := e.batchResolveCount("resource_origin", "https://static.example"); got != 1 {
		t.Errorf("static resolution lookups = %d, want 1", got)
	}
}

func TestRemoteGrantOriginsPartialFailureAndNoGrantOnAllFail(t *testing.T) {
	e := newTestEnv(t, htmlMessage("", batchRemoteHTML), baseCaps())
	ctx := context.Background()
	e.settings.addException("", domain.PrivacyException{Type: "resource_origin", Value: "https://static.example", Decision: "block"})

	d, failed := e.grantOrigins("https://cdn.example", "https://static.example", "https://unknown.example")
	if len(failed) != 2 {
		t.Fatalf("failures = %+v", failed)
	}
	if failed[0].Origin != "https://static.example" || failed[0].Reason != "blocked_by_exception" {
		t.Errorf("failures[0] = %+v", failed[0])
	}
	if failed[1].Origin != "https://unknown.example" || failed[1].Reason != "target_not_relevant" {
		t.Errorf("failures[1] = %+v", failed[1])
	}
	for _, img := range d.Viewer.Remote.Images {
		switch img.Origin {
		case "https://cdn.example":
			if img.Blocked || img.URL == "" {
				t.Errorf("partial success did not grant cdn: %+v", img)
			}
		case "https://static.example":
			if !img.Blocked || img.URL != "" || strings.Contains(img.Reason, "one_time_grant") {
				t.Errorf("blocked origin was granted: %+v", img)
			}
		}
	}
	if got := e.batchGrantCount("sess1"); got != 1 {
		t.Errorf("grant entries = %d, want 1", got)
	}

	// All-failed batch returns the single-target error and records no grant.
	if _, _, err := e.svc.GrantRemoteOrigins(ctx, "sess1", e.msgID, []string{"https://static.example"}); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "blocked_by_exception" {
		t.Errorf("all-failed blocked error = %v reason=%q", err, ReasonOf(err))
	}
	if _, _, err := e.svc.GrantRemoteOrigins(ctx, "sess1", e.msgID, []string{"https://unknown.example"}); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "target_not_relevant" {
		t.Errorf("all-failed irrelevant error = %v reason=%q", err, ReasonOf(err))
	}
	if got := e.batchGrantCount("sess1"); got != 1 {
		t.Errorf("failed batch changed grants: %d", got)
	}

	// Malformed origins reject the whole request before any grant is recorded.
	fresh := newTestEnv(t, htmlMessage("", batchRemoteHTML), baseCaps())
	if _, _, err := fresh.svc.GrantRemoteOrigins(ctx, "sess1", fresh.msgID, []string{"https://cdn.example", "http://cdn.example"}); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "invalid_target" {
		t.Errorf("malformed origin error = %v reason=%q", err, ReasonOf(err))
	}
	if got := fresh.batchGrantCount("sess1"); got != 0 {
		t.Errorf("malformed batch recorded %d grants", got)
	}
}

func TestRemoteGrantOriginsProtectsJunkPhishingSenderAndSession(t *testing.T) {
	ctx := context.Background()

	// Quoted images are never relevant to a one-time grant.
	q := newTestEnv(t, htmlMessage("", `<blockquote><img src="https://quoted.example/pixel.gif" alt="Quoted"></blockquote>`), baseCaps())
	if _, _, err := q.svc.GrantRemoteOrigins(ctx, "sess1", q.msgID, []string{"https://quoted.example"}); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "target_not_relevant" {
		t.Errorf("quoted origin error = %v reason=%q", err, ReasonOf(err))
	}
	if got := q.batchGrantCount("sess1"); got != 0 {
		t.Errorf("quoted batch recorded %d grants", got)
	}

	e := newTestEnv(t, htmlMessage("", batchRemoteHTML), baseCaps())
	e.settings.addException("", domain.PrivacyException{Type: "sender", Value: "sender@example.com", Decision: "block"})
	if _, _, err := e.svc.GrantRemoteOrigins(ctx, "sess1", e.msgID, []string{"https://cdn.example", "https://static.example"}); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "blocked_by_exception" {
		t.Errorf("sender block error = %v reason=%q", err, ReasonOf(err))
	}
	if got := e.batchGrantCount("sess1"); got != 0 {
		t.Errorf("sender-blocked batch recorded %d grants", got)
	}
	e.clearExceptions()

	e.cacheMeta(true, false)
	if _, _, err := e.svc.GrantRemoteOrigins(ctx, "sess1", e.msgID, []string{"https://cdn.example"}); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "junk" {
		t.Errorf("junk batch error = %v reason=%q", err, ReasonOf(err))
	}
	if got := e.batchGrantCount("sess1"); got != 0 {
		t.Errorf("junk batch recorded %d grants", got)
	}
	e.cacheMeta(false, true)
	if _, _, err := e.svc.GrantRemoteOrigins(ctx, "sess1", e.msgID, []string{"https://cdn.example"}); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "phishing" {
		t.Errorf("phishing batch error = %v reason=%q", err, ReasonOf(err))
	}
	if got := e.batchGrantCount("sess1"); got != 0 {
		t.Errorf("phishing batch recorded %d grants", got)
	}
	e.cacheMeta(false, false)

	// Grants stay bound to the reading session and clear on revoke or session end.
	if _, failed := e.grantOrigins("https://cdn.example", "https://static.example"); len(failed) != 0 {
		t.Fatalf("batch grant failures = %+v", failed)
	}
	other, err := e.svc.Detail(ctx, "sess2", e.msgID, "html")
	if err != nil {
		t.Fatalf("Detail sess2: %v", err)
	}
	for _, img := range other.Viewer.Remote.Images {
		if img.Origin != "https://tracker.example" && (!img.Blocked || img.URL != "") {
			t.Errorf("grant leaked to sess2: %+v", img)
		}
	}
	if err := e.svc.RevokeRemote(ctx, "sess1", e.msgID); err != nil {
		t.Fatalf("RevokeRemote: %v", err)
	}
	if got := e.batchGrantCount("sess1"); got != 0 {
		t.Errorf("revoke left %d grants", got)
	}
	if _, failed := e.grantOrigins("https://cdn.example"); len(failed) != 0 {
		t.Fatalf("re-grant failures = %+v", failed)
	}
	e.svc.ClearSession("sess1")
	if got := e.batchGrantCount("sess1"); got != 0 {
		t.Errorf("ClearSession left %d grants", got)
	}
}

func TestRemoteGrantOriginsLimit(t *testing.T) {
	e := newTestEnv(t, htmlMessage("", batchRemoteHTML), baseCaps())
	limit := e.svc.inlineLimits.MaxRemoteImages
	if limit <= 0 {
		t.Fatal("test env has no remote image limit")
	}
	origins := make([]string, 0, limit+1)
	for i := 0; i <= limit; i++ {
		origins = append(origins, "https://cdn.example")
	}
	if _, _, err := e.svc.GrantRemoteOrigins(context.Background(), "sess1", e.msgID, origins); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "too_many_origins" {
		t.Errorf("origin limit error = %v reason=%q", err, ReasonOf(err))
	}
	if got := e.batchGrantCount("sess1"); got != 0 {
		t.Errorf("over-limit batch recorded %d grants", got)
	}
}

type batchCountingSettings struct {
	*fakeSettings
	mu           sync.Mutex
	valueCalls   int
	resolveCalls int
}

func (c *batchCountingSettings) String(ctx context.Context, mailboxID, key string) (string, error) {
	c.mu.Lock()
	c.valueCalls++
	c.mu.Unlock()
	return c.fakeSettings.String(ctx, mailboxID, key)
}

func (c *batchCountingSettings) Bool(ctx context.Context, mailboxID, key string) (bool, error) {
	c.mu.Lock()
	c.valueCalls++
	c.mu.Unlock()
	return c.fakeSettings.Bool(ctx, mailboxID, key)
}

func (c *batchCountingSettings) ResolveException(ctx context.Context, mailboxID, typ, value string) (string, string, bool) {
	c.mu.Lock()
	c.resolveCalls++
	c.mu.Unlock()
	return c.fakeSettings.ResolveException(ctx, mailboxID, typ, value)
}

func (c *batchCountingSettings) snapshot() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.valueCalls, c.resolveCalls
}

func (c *batchCountingSettings) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.valueCalls = 0
	c.resolveCalls = 0
}

func TestRemoteGrantOriginsBuildsDetailOnce(t *testing.T) {
	e := newTestEnv(t, htmlMessage("", batchRemoteHTML), baseCaps())
	cs := &batchCountingSettings{fakeSettings: e.settings}
	e.svc.cfg.Settings = cs
	ctx := context.Background()

	cs.reset()
	if _, err := e.svc.Detail(ctx, "sess1", e.msgID, ""); err != nil {
		t.Fatalf("Detail: %v", err)
	}
	baseValues, baseResolves := cs.snapshot()
	if baseValues == 0 {
		t.Fatalf("Detail read no settings values")
	}

	cs.reset()
	if _, failed, err := e.svc.GrantRemoteOrigins(ctx, "sess1", e.msgID, []string{"https://cdn.example", "https://static.example", "https://cdn.example"}); err != nil || len(failed) != 0 {
		t.Fatalf("GrantRemoteOrigins: err=%v failed=%+v", err, failed)
	}
	values, resolves := cs.snapshot()
	if values != baseValues {
		t.Errorf("batch grant read %d settings values, single Detail reads %d; detail was built more than once", values, baseValues)
	}
	// The request reuses one exception snapshot, so validation and the
	// refreshed Detail do not resolve the same keys again.
	if resolves != baseResolves {
		t.Errorf("batch grant resolve lookups = %d, want %d", resolves, baseResolves)
	}
}

type readerSettingRepo struct {
	mu    sync.Mutex
	rows  map[string]domain.Setting
	gets  int
	lists int
}

func newReaderSettingRepo() *readerSettingRepo {
	return &readerSettingRepo{rows: map[string]domain.Setting{}}
}

func readerSettingKey(scope, owner, key string) string {
	return scope + "\x00" + owner + "\x00" + key
}

func (r *readerSettingRepo) putRaw(scope, owner, key, value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows[readerSettingKey(scope, owner, key)] = domain.Setting{
		Scope: scope, OwnerID: owner, Key: key, Value: value,
	}
}

func (r *readerSettingRepo) Get(ctx context.Context, scope, ownerID, key string) (*domain.Setting, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gets++
	row, ok := r.rows[readerSettingKey(scope, ownerID, key)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := row
	return &cp, nil
}

func (r *readerSettingRepo) Put(ctx context.Context, st *domain.Setting) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows[readerSettingKey(st.Scope, st.OwnerID, st.Key)] = *st
	return nil
}

func (r *readerSettingRepo) Delete(ctx context.Context, scope, ownerID, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rows, readerSettingKey(scope, ownerID, key))
	return nil
}

func (r *readerSettingRepo) List(ctx context.Context, scope, ownerID string) ([]domain.Setting, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lists++
	out := []domain.Setting{}
	for _, row := range r.rows {
		if row.Scope == scope && row.OwnerID == ownerID {
			out = append(out, row)
		}
	}
	return out, nil
}

func (r *readerSettingRepo) DeleteOwner(ctx context.Context, ownerID string) error { return nil }

func (r *readerSettingRepo) counts() (gets, lists int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gets, r.lists
}

func (r *readerSettingRepo) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gets, r.lists = 0, 0
}

type readerSettingsStore struct{ repo *readerSettingRepo }

func (s readerSettingsStore) Settings() domain.SettingRepo         { return s.repo }
func (s readerSettingsStore) Mailboxes() domain.MailboxRepo        { return nil }
func (s readerSettingsStore) Rules() domain.RuleRepo               { return nil }
func (s readerSettingsStore) Destinations() domain.DestinationRepo { return nil }

func TestReaderBulkSettingsSnapshotPerRequest(t *testing.T) {
	e := newTestEnv(t, htmlMessage("DKIM-Signature: fake\r\n", remoteHTML), baseCaps())
	e.cacheMeta(false, false)
	_, imageFetches := installCountingImages(t, e)
	repo := newReaderSettingRepo()
	repo.putRaw("global", "global", settings.KeyPrivacyExceptions,
		`{"global":[{"type":"sender_domain","value":"example.com","decision":"allow"},`+
			`{"type":"resource_origin","value":"https://track.example.com","decision":"block"}],`+
			`"byMailbox":{"mb1":[{"type":"resource_origin","value":"https://logo.example.net","decision":"allow"}]}}`)
	repo.putRaw("mailbox", "mb1", settings.KeyPrivacyExceptions,
		`{"byMailbox":{"mb1":[{"type":"sender","value":"sender@example.com","decision":"allow"}]}}`)
	repo.putRaw("mailbox", "mb1", settings.KeyRemoteDefault, `"block"`)
	e.svc.cfg.Settings = settings.New(readerSettingsStore{repo: repo})
	ctx := context.Background()

	repo.reset()
	d := e.detail("html")
	if d.Viewer.Remote.Images[0].Blocked || d.Viewer.Remote.Images[0].URL == "" {
		t.Fatalf("origin allow from global mailbox rules did not apply: %+v", d.Viewer.Remote.Images[0])
	}
	if !d.Viewer.Remote.Images[1].Blocked || !strings.Contains(d.Viewer.Remote.Images[1].Reason, "origin_block") {
		t.Fatalf("origin block did not override sender allow: %+v", d.Viewer.Remote.Images[1])
	}
	if gets, lists := repo.counts(); gets != 2 || lists != 2 {
		t.Fatalf("Detail settings reads = %d gets, %d lists; want one exception pair and one snapshot pair", gets, lists)
	}

	// Prefetch reads the remote default and one exceptions snapshot.
	repo.reset()
	if _, err := e.svc.Prefetch(ctx, "mb1", e.msgID, "prov1"); err != nil {
		t.Fatalf("Prefetch: %v", err)
	}
	if got := imageFetches.Load(); got != 1 {
		t.Fatalf("prefetch fetched %d images, want only the allowed origin image", got)
	}
	if gets, lists := repo.counts(); gets != 4 || lists != 0 {
		t.Fatalf("Prefetch settings reads = %d gets, %d lists; want 4 gets", gets, lists)
	}

	// Serving one cached image reads the default and exceptions once, with no
	// per-origin or per-key reads.
	repo.reset()
	if _, _, err := e.svc.CachedRemoteImage(ctx, "sess1", e.msgID, 1); err != nil {
		t.Fatalf("CachedRemoteImage: %v", err)
	}
	if gets, lists := repo.counts(); gets != 4 || lists != 0 {
		t.Fatalf("CachedRemoteImage settings reads = %d gets, %d lists; want 4 gets", gets, lists)
	}

	// A persisted mailbox block takes effect on the next request.
	repo.putRaw("mailbox", "mb1", settings.KeyPrivacyExceptions,
		`{"byMailbox":{"mb1":[{"type":"sender","value":"sender@example.com","decision":"allow"},`+
			`{"type":"resource_origin","value":"https://logo.example.net","decision":"block"}]}}`)
	repo.reset()
	if _, _, err := e.svc.CachedRemoteImage(ctx, "sess1", e.msgID, 1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("newly persisted origin block err = %v, want ErrNotFound", err)
	}
	if gets, _ := repo.counts(); gets != 4 {
		t.Fatalf("blocked CachedRemoteImage settings reads = %d gets, want 4", gets)
	}
}

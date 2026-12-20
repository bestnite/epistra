package sync

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"mail/internal/domain"
)

func seedMessage(t *testing.T, env *syncEnv, mailboxID, providerID, subject string, received time.Time) {
	t.Helper()
	m := msgMeta(providerID, "sender@example.org", subject, received, "INBOX")
	m.MailboxID = mailboxID
	m.ID = domain.MessageID(mailboxID, providerID)
	m.CachedAt = env.clock.Now()
	if err := env.store.Messages().UpsertMessage(context.Background(), m); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
}

func seedArrival(t *testing.T, env *syncEnv, mailboxID, providerID string, received time.Time) {
	t.Helper()
	rec := &domain.ArrivalRecord{
		ID: domain.NewID("arr"), MailboxID: mailboxID, MessageID: domain.MessageID(mailboxID, providerID),
		ProviderID: providerID, Kind: "arrival", Decision: "fallback", ReceivedAt: received, RecordedAt: env.clock.Now(),
	}
	if _, _, err := env.store.Arrivals().ClaimArrival(context.Background(), rec); err != nil {
		t.Fatalf("ClaimArrival: %v", err)
	}
}

func TestRetentionPrunePreservesDraftsUploadsAndLedger(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderGmail), "")
	env.addMailbox("mb2", string(domain.ProviderGmail), "")
	now := env.clock.Now()
	seedMessage(t, env, "mb", "p_old", "40 days", now.Add(-40*24*time.Hour))
	seedMessage(t, env, "mb", "p_mid", "20 days", now.Add(-20*24*time.Hour))
	seedMessage(t, env, "mb", "p_new", "1 day", now.Add(-24*time.Hour))
	seedMessage(t, env, "mb2", "q_20d", "other mailbox 20 days", now.Add(-20*24*time.Hour))
	for _, pid := range []string{"p_old", "p_mid", "p_new"} {
		seedArrival(t, env, "mb", pid, now.Add(-24*time.Hour))
	}

	rep, err := env.sched.RunRetention(context.Background(), now)
	if err != nil {
		t.Fatalf("RunRetention: %v", err)
	}
	if rep.Pruned != 1 || rep.Mailboxes != 2 || rep.Backfills != 0 {
		t.Fatalf("report=%+v", rep)
	}
	msgs := env.messages("mb")
	if len(msgs) != 2 {
		t.Fatalf("expected old message pruned, got %d cached", len(msgs))
	}
	if _, ok := msgs[domain.MessageID("mb", "p_old")]; ok {
		t.Fatal("40-day message survived 30-day retention")
	}
	if _, ok := msgs[domain.MessageID("mb", "p_mid")]; !ok {
		t.Fatal("20-day message wrongly pruned")
	}
	if others := env.messages("mb2"); len(others) != 1 {
		t.Fatalf("other mailbox inherited prune wrongly: %d", len(others))
	}
	for _, pid := range []string{"p_old", "p_mid", "p_new"} {
		if _, err := env.store.Arrivals().GetArrivalByProviderID(context.Background(), "mb", pid); err != nil {
			t.Fatalf("prune removed arrival ledger %s: %v", pid, err)
		}
	}
	env.store.with(func(d *fakeData) {
		if !d.draftIDs["d1"] || !d.uploadIDs["u1"] {
			t.Fatal("prune removed drafts/uploads")
		}
	})
	rec, ok, err := env.sched.loadRetentionRecord(context.Background(), "mb")
	if err != nil || !ok || rec.Days != 30 {
		t.Fatalf("retention record=%+v ok=%v err=%v", rec, ok, err)
	}

	// Decreasing a mailbox override prunes only beyond the smaller window and
	// never touches drafts, uploads or the ledger.
	env.settings.setMailbox("mb", "cache.retentionDays", 10)
	rep, err = env.sched.RunRetention(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Pruned != 1 {
		t.Fatalf("decrease report=%+v", rep)
	}
	msgs = env.messages("mb")
	if len(msgs) != 1 {
		t.Fatalf("after decrease cache=%d want 1", len(msgs))
	}
	if _, ok := msgs[domain.MessageID("mb", "p_new")]; !ok {
		t.Fatal("recent message pruned under 10-day retention")
	}
	for _, pid := range []string{"p_old", "p_mid", "p_new"} {
		if _, err := env.store.Arrivals().GetArrivalByProviderID(context.Background(), "mb", pid); err != nil {
			t.Fatalf("decrease removed ledger %s: %v", pid, err)
		}
	}
	env.store.with(func(d *fakeData) {
		if !d.draftIDs["d1"] || !d.uploadIDs["u1"] {
			t.Fatal("decrease removed drafts/uploads")
		}
	})
	fp := env.providers.get("mb")
	_, _, _, lists := fp.counts()
	if lists != 0 {
		t.Fatalf("decreasing retention performed backfill calls: %d", lists)
	}
}

func TestRetentionIncreaseBackfillSilent(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderGmail), "")
	dst := env.addDestination("dst", true)
	env.settings.setGlobal("notifications.fallbackDestinationIds", []string{dst.ID})
	fp := env.providers.get("mb")
	now := env.clock.Now()

	// First pass only records the current retention.
	rep, err := env.sched.RunRetention(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Backfills != 0 || len(rep.Results) != 1 || rep.Results[0].BackfillAttempted {
		t.Fatalf("initial report=%+v", rep)
	}
	_, _, _, lists := fp.counts()
	if lists != 0 {
		t.Fatalf("initial retention listed provider pages: %d", lists)
	}

	// Increasing retention triggers a silent backfill over older Inbox pages.
	env.settings.setGlobal("cache.retentionDays", 60)
	mRecentAt := now.Add(-2 * time.Hour) // within catch-up age, must still stay silent
	m20dAt := now.Add(-20 * 24 * time.Hour)
	m45dAt := now.Add(-45 * 24 * time.Hour)
	m70dAt := now.Add(-70 * 24 * time.Hour)
	setListHook(fp, func(ctx context.Context, folderID, pageToken string, limit int) (domain.MessagePage, error) {
		if folderID != "INBOX" {
			t.Fatalf("backfill folder=%q", folderID)
		}
		if limit != backfillPageSize {
			t.Fatalf("backfill limit=%d", limit)
		}
		switch pageToken {
		case "":
			return domain.MessagePage{Messages: []domain.MessageMeta{
				*mkMsg("m_recent", "Recent within catch-up", mRecentAt),
				*mkMsg("m_20d", "Twenty days", m20dAt),
			}, NextPageToken: "p2"}, nil
		case "p2":
			return domain.MessagePage{Messages: []domain.MessageMeta{
				*mkMsg("m_45d", "Forty five days", m45dAt),
				*mkMsg("m_70d", "Seventy days", m70dAt),
			}}, nil
		default:
			t.Fatalf("unexpected page token %q", pageToken)
			return domain.MessagePage{}, nil
		}
	})
	rep, err = env.sched.RunRetention(context.Background(), now)
	if err != nil {
		t.Fatalf("RunRetention: %v", err)
	}
	if rep.Backfills != 1 || len(rep.Results) != 1 {
		t.Fatalf("increase report=%+v", rep)
	}
	res := rep.Results[0]
	if res.RetentionDays != 60 || !res.BackfillAttempted || !res.BackfillComplete || res.BackfillError != "" || res.BackfillSkipped != "" {
		t.Fatalf("backfill result=%+v", res)
	}
	if !res.BackfillOldest.Equal(m45dAt) {
		t.Fatalf("backfill oldest=%v want %v", res.BackfillOldest, m45dAt)
	}
	_, _, _, lists = fp.counts()
	if lists != 2 {
		t.Fatalf("list pages=%d want 2", lists)
	}
	fp.mu.Lock()
	tokens := append([]string(nil), fp.listFolderTokens...)
	fp.mu.Unlock()
	if len(tokens) != 2 || tokens[0] != "" || tokens[1] != "p2" {
		t.Fatalf("page tokens=%v", tokens)
	}
	msgs := env.messages("mb")
	if len(msgs) != 3 {
		t.Fatalf("backfilled cache=%d want 3 (70d must be excluded)", len(msgs))
	}
	for _, pid := range []string{"m_recent", "m_20d", "m_45d"} {
		if _, ok := msgs[domain.MessageID("mb", pid)]; !ok {
			t.Fatalf("backfill missing %s", pid)
		}
		rec := env.arrival("mb", pid)
		if rec.Kind != "old" || rec.Decision != "old" || len(rec.NotificationJobIDs) != 0 {
			t.Fatalf("backfill ledger %s=%+v", pid, rec)
		}
	}
	if _, err := env.store.Arrivals().GetArrivalByProviderID(context.Background(), "mb", "m_70d"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("70-day message beyond retention was cached/ledgered: %v", err)
	}
	if len(env.jobs()) != 0 {
		t.Fatalf("silent backfill created jobs: %d", len(env.jobs()))
	}
	rec, ok, err := env.sched.loadRetentionRecord(context.Background(), "mb")
	if err != nil || !ok || rec.Days != 60 {
		t.Fatalf("retention record=%+v ok=%v err=%v", rec, ok, err)
	}
	rawBackfill, err := env.store.Meta().Get(context.Background(), backfillKey("mb"))
	if err != nil {
		t.Fatalf("backfill meta missing: %v", err)
	}
	var bf backfillRecord
	if err := json.Unmarshal([]byte(rawBackfill), &bf); err != nil {
		t.Fatalf("backfill meta invalid: %v", err)
	}
	if bf.Days != 60 || !bf.Complete || !bf.OldestReceivedAt.Equal(m45dAt) || bf.Error != "" {
		t.Fatalf("backfill meta=%+v", bf)
	}

	// Calling again at the same retention does nothing.
	rep, err = env.sched.RunRetention(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Backfills != 0 {
		t.Fatalf("repeat backfill report=%+v", rep)
	}
	_, _, _, lists = fp.counts()
	if lists != 2 {
		t.Fatalf("repeat retention listed pages: %d", lists)
	}

	// A failed backfill keeps the previous recorded retention so it is retried.
	env.settings.setGlobal("cache.retentionDays", 90)
	setListHook(fp, func(ctx context.Context, folderID, pageToken string, limit int) (domain.MessagePage, error) {
		return domain.MessagePage{}, errors.New("provider list failed")
	})
	rep, err = env.sched.RunRetention(context.Background(), now)
	if err != nil {
		t.Fatalf("failed backfill returned systemic error: %v", err)
	}
	res = rep.Results[0]
	if !res.BackfillAttempted || res.BackfillError != "provider_error" || res.BackfillComplete {
		t.Fatalf("failed backfill result=%+v", res)
	}
	rec, ok, _ = env.sched.loadRetentionRecord(context.Background(), "mb")
	if !ok || rec.Days != 60 {
		t.Fatalf("failed backfill advanced retention record: %+v ok=%v", rec, ok)
	}
	rawBackfill, _ = env.store.Meta().Get(context.Background(), backfillKey("mb"))
	if err := json.Unmarshal([]byte(rawBackfill), &bf); err != nil || bf.Error != "provider_error" {
		t.Fatalf("error backfill meta=%+v err=%v", bf, err)
	}
	m80dAt := now.Add(-80 * 24 * time.Hour)
	setListHook(fp, func(ctx context.Context, folderID, pageToken string, limit int) (domain.MessagePage, error) {
		return domain.MessagePage{Messages: []domain.MessageMeta{*mkMsg("m_80d", "Eighty days", m80dAt)}}, nil
	})
	rep, err = env.sched.RunRetention(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	res = rep.Results[0]
	if !res.BackfillAttempted || !res.BackfillComplete || res.BackfillError != "" {
		t.Fatalf("retry backfill result=%+v", res)
	}
	rec, ok, _ = env.sched.loadRetentionRecord(context.Background(), "mb")
	if !ok || rec.Days != 90 {
		t.Fatalf("retry did not record retention: %+v", rec)
	}
	if _, ok := env.messages("mb")[domain.MessageID("mb", "m_80d")]; !ok {
		t.Fatal("retry backfill did not cache 80-day message")
	}
	if len(env.jobs()) != 0 {
		t.Fatalf("retry backfill alerted: %d jobs", len(env.jobs()))
	}

	// Decreasing retention again prunes newly out-of-window cache but never
	// backfills or removes drafts/uploads/ledger.
	env.settings.setGlobal("cache.retentionDays", 30)
	beforeListCalls := func() int {
		_, _, _, n := fp.counts()
		return n
	}()
	rep, err = env.sched.RunRetention(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Pruned != 2 { // m_45d and m_80d
		t.Fatalf("decrease prune report=%+v", rep)
	}
	if beforeListCalls != func() int { _, _, _, n := fp.counts(); return n }() {
		t.Fatal("decreasing retention called provider listing")
	}
	for _, pid := range []string{"m_45d", "m_80d"} {
		if _, err := env.store.Arrivals().GetArrivalByProviderID(context.Background(), "mb", pid); err != nil {
			t.Fatalf("decrease removed ledger %s: %v", pid, err)
		}
	}
	env.store.with(func(d *fakeData) {
		if !d.draftIDs["d1"] || !d.uploadIDs["u1"] {
			t.Fatal("decrease removed drafts/uploads")
		}
	})
}

func mkMsg(providerID, subject string, received time.Time) *domain.MessageMeta {
	return &domain.MessageMeta{
		ProviderID:  providerID,
		Subject:     subject,
		FromAddress: "sender@example.org",
		ReceivedAt:  received,
		Unread:      true,
		FolderIDs:   []string{"INBOX"},
	}
}

func TestRetentionIncreaseWhileInactiveSkipsBackfillForRetry(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderGmail), "")
	now := env.clock.Now()
	if _, err := env.sched.RunRetention(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	env.settings.setGlobal("cache.retentionDays", 60)
	env.store.with(func(d *fakeData) { d.mailboxes["mb"].State = domain.MailboxPaused })
	env.providers.get("mb").mu.Lock()
	env.providers.get("mb").listHook = func(ctx context.Context, folderID, pageToken string, limit int) (domain.MessagePage, error) {
		return domain.MessagePage{Messages: []domain.MessageMeta{*mkMsg("p1", "Paused backfill", now.Add(-10*24*time.Hour))}}, nil
	}
	env.providers.get("mb").mu.Unlock()
	rep, err := env.sched.RunRetention(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Results[0].BackfillSkipped != "mailbox_inactive" || rep.Results[0].BackfillAttempted {
		t.Fatalf("inactive result=%+v", rep.Results[0])
	}
	_, _, _, lists := env.providers.get("mb").counts()
	if lists != 0 {
		t.Fatalf("inactive mailbox backfilled: %d", lists)
	}
	rec, ok, _ := env.sched.loadRetentionRecord(context.Background(), "mb")
	if !ok || rec.Days != 30 {
		t.Fatalf("inactive increase advanced record: %+v", rec)
	}
	env.store.with(func(d *fakeData) { d.mailboxes["mb"].State = domain.MailboxActive })
	rep, err = env.sched.RunRetention(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Results[0].BackfillAttempted || rep.Results[0].BackfillError != "" {
		t.Fatalf("active retry result=%+v", rep.Results[0])
	}
	rec, ok, _ = env.sched.loadRetentionRecord(context.Background(), "mb")
	if !ok || rec.Days != 60 {
		t.Fatalf("active retry did not advance record: %+v", rec)
	}
	if _, ok := env.messages("mb")[domain.MessageID("mb", "p1")]; !ok {
		t.Fatal("active retry backfill did not cache message")
	}
}

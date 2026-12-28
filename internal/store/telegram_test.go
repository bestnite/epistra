package store

import (
	"errors"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestTelegramActionAndPollerRepos(t *testing.T) {
	ctx := testCtx(t)
	st := openTestSQLite(t)
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	actions := st.TelegramActions()

	if _, err := actions.GetTelegramAction(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing action err = %v", err)
	}
	a1 := &domain.TelegramAction{
		TokenHash: "h1", DestinationID: "dst1", ChatID: "42", MailboxID: "mb1",
		MessageID: "m1", CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}
	a2 := &domain.TelegramAction{
		TokenHash: "h2", DestinationID: "dst2", ChatID: "43", MailboxID: "mb2",
		MessageID: "m2", CreatedAt: now, ExpiresAt: now.Add(-time.Hour),
	}
	for _, a := range []*domain.TelegramAction{a1, a2} {
		if err := actions.CreateTelegramAction(ctx, a); err != nil {
			t.Fatalf("CreateTelegramAction: %v", err)
		}
	}
	got, err := actions.GetTelegramAction(ctx, "h1")
	if err != nil {
		t.Fatalf("GetTelegramAction: %v", err)
	}
	if got.TokenHash != "h1" || got.DestinationID != "dst1" || got.ChatID != "42" ||
		got.MailboxID != "mb1" || got.MessageID != "m1" || !got.ExpiresAt.Equal(a1.ExpiresAt) {
		t.Fatalf("action = %+v", got)
	}
	n, err := actions.DeleteExpiredTelegramActions(ctx, now)
	if err != nil || n != 1 {
		t.Fatalf("DeleteExpiredTelegramActions n=%d err=%v", n, err)
	}
	if _, err := actions.GetTelegramAction(ctx, "h2"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expired action still present: %v", err)
	}
	if err := actions.DeleteTelegramActionsByMailbox(ctx, "mb1"); err != nil {
		t.Fatalf("DeleteTelegramActionsByMailbox: %v", err)
	}
	if _, err := actions.GetTelegramAction(ctx, "h1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("mailbox action still present: %v", err)
	}

	a3 := &domain.TelegramAction{
		TokenHash: "h3", DestinationID: "dst3", ChatID: "42", MailboxID: "mb3",
		MessageID: "m3", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	if err := actions.CreateTelegramAction(ctx, a3); err != nil {
		t.Fatalf("CreateTelegramAction a3: %v", err)
	}
	if err := actions.DeleteTelegramActionsByDestination(ctx, "dst3"); err != nil {
		t.Fatalf("DeleteTelegramActionsByDestination: %v", err)
	}
	if _, err := actions.GetTelegramAction(ctx, "h3"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("destination action still present: %v", err)
	}

	pollers := st.TelegramPollers()
	if _, err := pollers.GetTelegramPoller(ctx, "th1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing poller err = %v", err)
	}
	state := &domain.TelegramPollerState{
		TokenHash:    "th1",
		NextUpdateID: 17,
		Chats: []domain.TelegramPollerChat{
			{ID: "42", Type: "private", Title: "Alice", Username: "alice", MessageThreadID: 0},
			{ID: "-1001", Type: "supergroup", Title: "Team", MessageThreadID: 7},
		},
		LastError: "network_error",
		UpdatedAt: now,
	}
	if err := pollers.SaveTelegramPoller(ctx, state); err != nil {
		t.Fatalf("SaveTelegramPoller: %v", err)
	}
	gotState, err := pollers.GetTelegramPoller(ctx, "th1")
	if err != nil {
		t.Fatalf("GetTelegramPoller: %v", err)
	}
	if gotState.NextUpdateID != 17 || gotState.LastError != "network_error" || len(gotState.Chats) != 2 ||
		gotState.Chats[0].ID != "42" || gotState.Chats[1].MessageThreadID != 7 || !gotState.UpdatedAt.Equal(now) {
		t.Fatalf("poller state = %+v", gotState)
	}
	state.NextUpdateID = 18
	state.LastError = ""
	if err := pollers.SaveTelegramPoller(ctx, state); err != nil {
		t.Fatalf("SaveTelegramPoller update: %v", err)
	}
	gotState, err = pollers.GetTelegramPoller(ctx, "th1")
	if err != nil || gotState.NextUpdateID != 18 || gotState.LastError != "" {
		t.Fatalf("updated poller state = %+v err=%v", gotState, err)
	}
	if err := pollers.DeleteTelegramPoller(ctx, "th1"); err != nil {
		t.Fatalf("DeleteTelegramPoller: %v", err)
	}
	if _, err := pollers.GetTelegramPoller(ctx, "th1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("deleted poller still present: %v", err)
	}
}

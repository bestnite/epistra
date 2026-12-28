package viewstate

import (
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNewDefaultsTTL(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, ttl := range []time.Duration{0, -time.Second} {
		s := New(ttl, func() time.Time { return now })
		if err := s.Put("tab-1", ScopeUnifiedInbox, "", ""); err != nil {
			t.Fatalf("Put: %v", err)
		}
		views := s.Active()
		if len(views) != 1 {
			t.Fatalf("Active len = %d, want 1", len(views))
		}
		if got, want := views[0].ExpiresAt, now.Add(90*time.Second); !got.Equal(want) {
			t.Fatalf("ExpiresAt = %v, want %v", got, want)
		}
	}
}

func TestNilNowFallsBackToTimeNow(t *testing.T) {
	s := New(time.Minute, nil)
	if err := s.Put("tab-1", ScopeUnifiedInbox, "", ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	views := s.Active()
	if len(views) != 1 {
		t.Fatalf("Active len = %d, want 1", len(views))
	}
	if views[0].ExpiresAt.Before(time.Now()) || views[0].ExpiresAt.After(time.Now().Add(2*time.Minute)) {
		t.Fatalf("ExpiresAt = %v, not near now+1m", views[0].ExpiresAt)
	}
}

func TestActivePrunesExpiredViews(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := New(30*time.Second, func() time.Time { return now })
	if err := s.Put("tab-1", ScopeUnifiedInbox, "", ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	now = now.Add(29 * time.Second)
	if got := len(s.Active()); got != 1 {
		t.Fatalf("Active before expiry len = %d, want 1", got)
	}
	// Exactly at expiry the view is no longer active.
	now = now.Add(time.Second)
	if got := s.Active(); len(got) != 0 {
		t.Fatalf("Active at expiry = %+v, want empty", got)
	}
	// Expired entry was pruned from the store.
	s.mu.Lock()
	size := len(s.views)
	s.mu.Unlock()
	if size != 0 {
		t.Fatalf("store size = %d, want 0 after pruning", size)
	}
}

func TestPutUpsertRefreshesExpiry(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := New(30*time.Second, func() time.Time { return now })
	if err := s.Put("tab-1", ScopeUnifiedInbox, "", ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	now = now.Add(20 * time.Second)
	putAt := now
	if err := s.Put("tab-1", ScopeFolder, "mb-1", "folder-1"); err != nil {
		t.Fatalf("Put upsert: %v", err)
	}
	now = now.Add(20 * time.Second) // past first expiry, inside refreshed ttl
	views := s.Active()
	if len(views) != 1 {
		t.Fatalf("Active len = %d, want 1", len(views))
	}
	v := views[0]
	if v.ID != "tab-1" || v.Scope != ScopeFolder || v.MailboxID != "mb-1" || v.FolderID != "folder-1" {
		t.Fatalf("view = %+v", v)
	}
	if want := putAt.Add(30 * time.Second); !v.ExpiresAt.Equal(want) {
		t.Fatalf("ExpiresAt = %v, want %v", v.ExpiresAt, want)
	}
	// Upsert replaced rather than added.
	if got := len(s.Active()); got != 1 {
		t.Fatalf("Active len after upsert = %d, want 1", got)
	}
}

func TestActiveSortedByID(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := New(time.Minute, func() time.Time { return now })
	for _, id := range []string{"tab-c", "tab-a", "tab-b"} {
		if err := s.Put(id, ScopeUnifiedInbox, "", ""); err != nil {
			t.Fatalf("Put(%s): %v", id, err)
		}
	}
	views := s.Active()
	if len(views) != 3 {
		t.Fatalf("Active len = %d, want 3", len(views))
	}
	for i, want := range []string{"tab-a", "tab-b", "tab-c"} {
		if views[i].ID != want {
			t.Fatalf("views[%d].ID = %q, want %q", i, views[i].ID, want)
		}
	}
}

func TestDeleteRemovesView(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := New(time.Minute, func() time.Time { return now })
	if err := s.Put("tab-1", ScopeUnifiedInbox, "", ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := s.Put("tab-2", ScopeUnifiedInbox, "", ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	s.Delete("tab-1")
	views := s.Active()
	if len(views) != 1 || views[0].ID != "tab-2" {
		t.Fatalf("views after delete = %+v", views)
	}
	// Deleting an unknown id is a no-op.
	s.Delete("missing")
	if got := len(s.Active()); got != 1 {
		t.Fatalf("Active len = %d, want 1", got)
	}
}

func TestValidation(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := New(time.Minute, func() time.Time { return now })
	long := strings.Repeat("a", 129)
	max := strings.Repeat("a", 128)

	valid := []struct {
		name         string
		id, scope    string
		mailbox, fld string
	}{
		{"unified", "tab-1", string(ScopeUnifiedInbox), "", ""},
		{"folder", "tab-1", string(ScopeFolder), "mb-1", "folder-1"},
		{"max length ids", max, string(ScopeFolder), max, max},
		{"unicode id", "标签-1", string(ScopeUnifiedInbox), "", ""},
	}
	for _, tc := range valid {
		if err := s.Put(tc.id, Scope(tc.scope), tc.mailbox, tc.fld); err != nil {
			t.Errorf("%s: Put returned %v, want nil", tc.name, err)
		}
	}

	invalid := []struct {
		name         string
		id           string
		scope        Scope
		mailbox, fld string
		want         error
	}{
		{"empty id", "", ScopeUnifiedInbox, "", "", ErrInvalidID},
		{"id too long", long, ScopeUnifiedInbox, "", "", ErrInvalidID},
		{"id control char", "tab\n1", ScopeUnifiedInbox, "", "", ErrInvalidID},
		{"id nul", "tab\x001", ScopeUnifiedInbox, "", "", ErrInvalidID},
		{"id only spaces", "   ", ScopeUnifiedInbox, "", "", ErrInvalidID},
		{"unknown scope", "tab-1", Scope("all"), "", "", ErrInvalidScope},
		{"empty scope", "tab-1", Scope(""), "", "", ErrInvalidScope},
		{"unified with mailbox", "tab-1", ScopeUnifiedInbox, "mb-1", "", ErrInvalidTarget},
		{"unified with folder", "tab-1", ScopeUnifiedInbox, "", "folder-1", ErrInvalidTarget},
		{"unified with both", "tab-1", ScopeUnifiedInbox, "mb-1", "folder-1", ErrInvalidTarget},
		{"folder missing mailbox", "tab-1", ScopeFolder, "", "folder-1", ErrInvalidTarget},
		{"folder missing folder", "tab-1", ScopeFolder, "mb-1", "", ErrInvalidTarget},
		{"folder mailbox too long", "tab-1", ScopeFolder, long, "folder-1", ErrInvalidTarget},
		{"folder id control char", "tab-1", ScopeFolder, "mb-1", "folder\x01", ErrInvalidTarget},
	}
	for _, tc := range invalid {
		err := s.Put(tc.id, tc.scope, tc.mailbox, tc.fld)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: Put error = %v, want %v", tc.name, err, tc.want)
		}
	}
	// None of the rejected calls should have created or changed a view.
	// (The valid cases above remain; "tab-1" stays a folder view.)
	for _, v := range s.Active() {
		if v.ID == "tab-1" && v.Scope != ScopeFolder {
			t.Fatalf("rejected Put mutated view: %+v", v)
		}
	}
}

func TestConcurrentAccess(t *testing.T) {
	now := time.Now()
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	s := New(time.Minute, clock)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			id := "tab-" + string(rune('a'+n))
			for j := 0; j < 200; j++ {
				_ = s.Put(id, ScopeFolder, "mb", "f")
				_ = s.Active()
				if j%7 == 0 {
					s.Delete(id)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestPutForSessionEnforcesCapsAndSessionBinding(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	s := New(time.Hour, clock)

	// Each new view advances expiry so eviction order is deterministic.
	for i := 0; i < MaxViewsPerSession+1; i++ {
		now = now.Add(time.Second)
		id := "tab-" + strconv.Itoa(i)
		if err := s.PutForSession(id, "sess-a", ScopeUnifiedInbox, "", ""); err != nil {
			t.Fatalf("PutForSession(%s): %v", id, err)
		}
	}
	count := 0
	for _, v := range s.Active() {
		if v.SessionID == "sess-a" {
			count++
		}
	}
	if count != MaxViewsPerSession {
		t.Fatalf("session views = %d, want %d", count, MaxViewsPerSession)
	}
	// Another session cannot overwrite or delete a bound view.
	if err := s.PutForSession("tab-1", "sess-b", ScopeUnifiedInbox, "", ""); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("cross-session overwrite err = %v, want ErrInvalidID", err)
	}
	s.DeleteForSession("tab-2", "sess-b")
	found := false
	for _, v := range s.Active() {
		if v.ID == "tab-2" {
			found = true
		}
	}
	if !found {
		t.Fatal("cross-session delete removed another session's view")
	}

	// The global cap also evicts the oldest registration across sessions.
	for i := 0; i < MaxViews+1; i++ {
		now = now.Add(time.Second)
		id := "global-" + strconv.Itoa(i)
		if err := s.PutForSession(id, "sess-"+strconv.Itoa(i%8), ScopeUnifiedInbox, "", ""); err != nil {
			t.Fatalf("PutForSession(%s): %v", id, err)
		}
	}
	if got := len(s.Active()); got > MaxViews {
		t.Fatalf("global views = %d, want <= %d", got, MaxViews)
	}
}

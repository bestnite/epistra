package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
)

type metaKeyRecordingStore struct {
	domain.Store
	mu      sync.Mutex
	prefix  [][]string
	failErr error
}

func (s *metaKeyRecordingStore) MetaKeysByPrefix(ctx context.Context, prefixes []string) (map[string]bool, error) {
	s.mu.Lock()
	s.prefix = append(s.prefix, append([]string(nil), prefixes...))
	err := s.failErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	reader, ok := s.Store.(domain.MetaKeyReader)
	if !ok {
		return nil, errors.New("store has no MetaKeyReader")
	}
	return reader.MetaKeysByPrefix(ctx, prefixes)
}

func (s *metaKeyRecordingStore) calls() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.prefix))
	for i := range s.prefix {
		out[i] = append([]string(nil), s.prefix[i]...)
	}
	return out
}

func (s *metaKeyRecordingStore) setErr(err error) {
	s.mu.Lock()
	s.failErr = err
	s.mu.Unlock()
}

func TestStatusProgressMetaKeysUseSharedFormat(t *testing.T) {
	e := newMailTestEnv(t)
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	due := now.Add(time.Hour)
	e.insertMailbox("mb_meta", "imap", domain.MailboxActive, domain.ProviderConfig{})

	archiveRaw, err := json.Marshal(domain.ArchiveState{
		Status: domain.ArchiveRunning, EnumerationDone: true, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("marshal archive state: %v", err)
	}
	if err := e.core.Store.Meta().Set(e.ctx, domain.OfflineArchiveStateMetaKey("mb_meta"), string(archiveRaw)); err != nil {
		t.Fatalf("set archive state: %v", err)
	}
	headerRaw, err := json.Marshal(map[string]any{
		"status": "indexing", "initialized": true,
		"folders": []map[string]any{{
			"folderId": "INBOX", "name": "Inbox", "role": "inbox", "status": "indexing",
		}},
	})
	if err != nil {
		t.Fatalf("marshal header state: %v", err)
	}
	if err := e.core.Store.Meta().Set(e.ctx, domain.HeaderIndexStateMetaKey("mb_meta"), string(headerRaw)); err != nil {
		t.Fatalf("set header state: %v", err)
	}
	if err := e.core.Store.Meta().Set(e.ctx, domain.SyncInitDueMetaKey("mb_meta"), strconv.FormatInt(due.UnixMilli(), 10)); err != nil {
		t.Fatalf("set init due: %v", err)
	}

	recorder := &metaKeyRecordingStore{Store: e.core.Store}
	e.core.Store = recorder
	check := func(label string) {
		t.Helper()
		status, _, body := e.do(http.MethodGet, "/api/status/summary", nil, true, false)
		mailTestWantStatus(t, label, status, http.StatusOK, body)
		doc := mailTestJSON(t, label, body)
		mailboxes, ok := doc["mailboxes"].([]any)
		if !ok || len(mailboxes) != 1 {
			t.Fatalf("%s mailboxes = %#v", label, doc["mailboxes"])
		}
		view, ok := mailboxes[0].(map[string]any)
		if !ok || view["id"] != "mb_meta" {
			t.Fatalf("%s mailbox view = %#v", label, mailboxes[0])
		}
		archive, ok := view["archive"].(map[string]any)
		if !ok || archive["status"] != domain.ArchiveRunning {
			t.Fatalf("%s archive = %#v", label, view["archive"])
		}
		header, ok := view["headerIndex"].(map[string]any)
		if !ok || header["status"] != "indexing" {
			t.Fatalf("%s headerIndex = %#v", label, view["headerIndex"])
		}
		nextRaw, ok := view["nextRunAt"].(string)
		if !ok {
			t.Fatalf("%s nextRunAt = %#v", label, view["nextRunAt"])
		}
		next, err := time.Parse(time.RFC3339Nano, nextRaw)
		if err != nil || !next.Equal(due) {
			t.Fatalf("%s nextRunAt = %q (parse err %v), want %v", label, nextRaw, err, due)
		}
	}

	check("batched status")
	calls := recorder.calls()
	if len(calls) != 1 || !reflect.DeepEqual(calls[0], domain.ProgressMetaPrefixes()) {
		t.Fatalf("MetaKeysByPrefix calls = %#v, want [%#v]", calls, domain.ProgressMetaPrefixes())
	}

	// A failed batch lookup falls back to the original per-mailbox behavior
	// rather than failing status.
	recorder.setErr(errors.New("meta scan failed"))
	check("fallback status")
	if calls := recorder.calls(); len(calls) != 2 {
		t.Fatalf("MetaKeysByPrefix call count after fallback = %d, want 2", len(calls))
	}
}

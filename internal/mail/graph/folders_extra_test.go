package graph

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestListFoldersSkipsKnownLeafChildRequests(t *testing.T) {
	srv := newGraphTestServer(t)
	var childRequests sync.Map
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1.0/me/mailFolders":
			jsonReply(200, `{"value":[
				{"id":"f-leaf","displayName":"Leaf","childFolderCount":0,"totalItemCount":1,"unreadItemCount":0},
				{"id":"f-parent","displayName":"Parent","childFolderCount":1},
				{"id":"f-unknown","displayName":"Unknown"}
			]}`)(w, r)
		case r.URL.Path == "/v1.0/me/mailFolders/f-parent/childFolders":
			childRequests.Store("f-parent", true)
			jsonReply(200, `{"value":[{"id":"c-one","displayName":"One","parentFolderId":"f-parent","childFolderCount":0}]}`)(w, r)
		case r.URL.Path == "/v1.0/me/mailFolders/f-unknown/childFolders":
			childRequests.Store("f-unknown", true)
			jsonReply(200, `{"value":[{"id":"c-two","displayName":"Two","parentFolderId":"f-unknown","childFolderCount":0}]}`)(w, r)
		case strings.HasSuffix(r.URL.Path, "/childFolders"):
			childRequests.Store(r.URL.Path, true)
			t.Errorf("unexpected childFolders request %s", r.URL.Path)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	p := srv.provider(time.Now())
	folders, err := p.ListFolders(context.Background())
	if err != nil {
		t.Fatalf("ListFolders: %v", err)
	}
	got := make(map[string]bool, len(folders))
	for _, f := range folders {
		got[f.ProviderID] = true
	}
	for _, id := range []string{"f-leaf", "f-parent", "f-unknown", "c-one", "c-two"} {
		if !got[id] {
			t.Fatalf("folders = %+v, missing %s", folders, id)
		}
	}
	for _, id := range []string{"f-leaf", "c-one", "c-two"} {
		if _, ok := childRequests.Load(id); ok {
			t.Fatalf("known leaf %s requested childFolders", id)
		}
	}
	if _, ok := childRequests.Load("/v1.0/me/mailFolders/f-leaf/childFolders"); ok {
		t.Fatal("known leaf requested childFolders")
	}
	if n := len(srv.requests()); n != 3 {
		t.Fatalf("folder requests = %d, want 3", n)
	}
}

func TestFolderCountsFetchesFreshCountsAcrossCalls(t *testing.T) {
	srv := newGraphTestServer(t)
	var mu sync.Mutex
	total, unread := 5, 2
	topCalls := 0
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/me/mailFolders" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		topCalls++
		tot, unr := total, unread
		mu.Unlock()
		jsonReply(200, fmt.Sprintf(`{"value":[{"id":"f-leaf","displayName":"Leaf","childFolderCount":0,"totalItemCount":%d,"unreadItemCount":%d}]}`, tot, unr))(w, r)
	})
	p := srv.provider(time.Now())
	folders, err := p.ListFolders(context.Background())
	if err != nil || len(folders) != 1 || folders[0].TotalCount != 5 || folders[0].UnreadCount != 2 {
		t.Fatalf("ListFolders = %+v, %v", folders, err)
	}
	mu.Lock()
	total, unread = 9, 4
	mu.Unlock()
	counts, err := p.FolderCounts(context.Background())
	if err != nil || len(counts) != 1 || counts[0].TotalCount != 9 || counts[0].UnreadCount != 4 {
		t.Fatalf("FolderCounts = %+v, %v (independent call must not reuse stale counts)", counts, err)
	}
	mu.Lock()
	gotCalls := topCalls
	total, unread = 12, 6
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("top folder requests = %d, want 2 after independent FolderCounts", gotCalls)
	}
	listed, err := p.ListFolders(context.Background())
	if err != nil || len(listed) != 1 || listed[0].TotalCount != 12 || listed[0].UnreadCount != 6 {
		t.Fatalf("ListFolders = %+v, %v (independent call must fetch fresh counts)", listed, err)
	}
	mu.Lock()
	gotCalls = topCalls
	mu.Unlock()
	if gotCalls != 3 {
		t.Fatalf("top folder requests = %d, want 3 after independent ListFolders", gotCalls)
	}
}

func TestListFoldersCoalescesOnlyInFlightTraversal(t *testing.T) {
	srv := newGraphTestServer(t)
	p := srv.provider(time.Now())
	load := &folderLoad{done: make(chan struct{})}
	load.folders = []domain.Folder{{ID: "fld-1", ProviderID: "f-1", Name: "Inbox"}}
	p.folderMu.Lock()
	p.folderLoad = load
	p.folderMu.Unlock()

	type result struct {
		folders []domain.Folder
		err     error
	}
	done := make(chan result, 1)
	go func() {
		folders, err := p.FolderCounts(context.Background())
		done <- result{folders: folders, err: err}
	}()
	close(load.done)

	res := <-done
	if res.err != nil || len(res.folders) != 1 || res.folders[0].ProviderID != "f-1" {
		t.Fatalf("FolderCounts = %+v, %v, want in-flight traversal result", res.folders, res.err)
	}
	if n := len(srv.requests()); n != 0 {
		t.Fatalf("HTTP requests = %d, want 0 when joining an in-flight traversal", n)
	}
}

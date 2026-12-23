package graph

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"mail/internal/domain"
)

const (
	maxFolderPages   = 50
	maxFolderCount   = 2000
	maxFolderFetches = 2500

	folderCacheFreshFor = 5 * time.Second
)

type graphFolder struct {
	ID               string `json:"id"`
	DisplayName      string `json:"displayName"`
	ParentFolderID   string `json:"parentFolderId"`
	WellKnownName    string `json:"wellKnownName"`
	TotalItemCount   *int64 `json:"totalItemCount"`
	UnreadItemCount  *int64 `json:"unreadItemCount"`
	ChildFolderCount *int64 `json:"childFolderCount"`
}

type graphFolderList struct {
	Value    []graphFolder `json:"value"`
	NextLink string        `json:"@odata.nextLink"`
}

func stableFolderID(mailboxID, providerID string) string {
	return "gfg_" + base64.RawURLEncoding.EncodeToString([]byte(mailboxID+"\x00"+providerID))
}

func graphRole(wellKnownName string) domain.FolderRole {
	switch strings.ToLower(strings.TrimSpace(wellKnownName)) {
	case "inbox":
		return domain.FolderInbox
	case "sentitems":
		return domain.FolderSent
	case "drafts":
		return domain.FolderDrafts
	case "deleteditems":
		return domain.FolderTrash
	case "junkemail":
		return domain.FolderJunk
	case "archive":
		return domain.FolderArchive
	default:
		return domain.FolderOther
	}
}

type folderFetchState struct {
	requests int
	folders  int
}

type folderLoad struct {
	done    chan struct{}
	folders []domain.Folder
	err     error
}

func cloneFolders(in []domain.Folder) []domain.Folder {
	out := make([]domain.Folder, len(in))
	copy(out, in)
	return out
}

func (p *Provider) invalidateFolderCache() {
	p.folderMu.Lock()
	p.folderCache = nil
	p.folderCacheAt = time.Time{}
	p.folderReusable = false
	p.folderMu.Unlock()
}

// fetchFolderCollection follows @odata.nextLink pages for one folder
// collection. It validates every link before sending credentials.
func (p *Provider) fetchFolderCollection(ctx context.Context, path string, query url.Values, state *folderFetchState) ([]graphFolder, error) {
	out := make([]graphFolder, 0)
	fullURL := p.endpoint(path, query)
	for page := 0; ; page++ {
		if page >= maxFolderPages {
			return nil, fmt.Errorf("%w: graph folder pagination exceeded the safety limit", domain.ErrUnavailable)
		}
		state.requests++
		if state.requests > maxFolderFetches {
			return nil, fmt.Errorf("%w: graph folder traversal exceeded the request limit", domain.ErrUnavailable)
		}
		var resp graphFolderList
		if err := p.getJSONURL(ctx, fullURL, &resp); err != nil {
			return nil, err
		}
		out = append(out, resp.Value...)
		state.folders += len(resp.Value)
		if state.folders > maxFolderCount {
			return nil, fmt.Errorf("%w: graph folder count exceeded the safety limit", domain.ErrUnavailable)
		}
		if strings.TrimSpace(resp.NextLink) == "" {
			return out, nil
		}
		next, err := p.validateLink(resp.NextLink)
		if err != nil {
			return nil, err
		}
		fullURL = next
	}
}

func sortFolders(folders []graphFolder) {
	sort.SliceStable(folders, func(i, j int) bool {
		ni := strings.ToLower(strings.TrimSpace(folders[i].DisplayName))
		nj := strings.ToLower(strings.TrimSpace(folders[j].DisplayName))
		if ni != nj {
			return ni < nj
		}
		return folders[i].ID < folders[j].ID
	})
}

// ListFolders lists Microsoft Graph mail folders breadth-first, including
// nested child folders, with deterministic sibling ordering.
func (p *Provider) ListFolders(ctx context.Context) ([]domain.Folder, error) {
	return p.listFolders(ctx)
}

// listFolders coalesces concurrent traversals. A completed traversal can be
// reused once by a following listing or counts refresh, then the next call
// fetches fresh provider counts. Mutations and delta events invalidate it.
func (p *Provider) listFolders(ctx context.Context) ([]domain.Folder, error) {
	p.folderMu.Lock()
	if load := p.folderLoad; load != nil {
		p.folderMu.Unlock()
		select {
		case <-load.done:
			if load.err != nil {
				return nil, load.err
			}
			return cloneFolders(load.folders), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if p.folderCache != nil && p.folderReusable &&
		time.Since(p.folderCacheAt) < folderCacheFreshFor {
		out := cloneFolders(p.folderCache)
		p.folderReusable = false
		p.folderMu.Unlock()
		return out, nil
	}
	load := &folderLoad{done: make(chan struct{})}
	p.folderLoad = load
	p.folderMu.Unlock()

	folders, err := p.fetchFolders(ctx)

	p.folderMu.Lock()
	load.folders = folders
	load.err = err
	if err == nil {
		p.folderCache = cloneFolders(folders)
		p.folderCacheAt = time.Now()
		p.folderReusable = true
	}
	p.folderLoad = nil
	close(load.done)
	p.folderMu.Unlock()
	if err != nil {
		return nil, err
	}
	return folders, nil
}

func (p *Provider) fetchFolders(ctx context.Context) ([]domain.Folder, error) {
	state := &folderFetchState{}
	topQuery := url.Values{}
	// Graph v1.0 rejects "wellKnownName" in $select even though the default
	// folder projection includes it, so folders are fetched without $select.
	topQuery.Set("$top", "100")
	top, err := p.fetchFolderCollection(ctx, "/me/mailFolders", topQuery, state)
	if err != nil {
		return nil, err
	}
	now := p.now()
	seen := make(map[string]bool)
	result := make([]domain.Folder, 0, len(top))

	convert := func(f graphFolder) domain.Folder {
		name := strings.TrimSpace(f.DisplayName)
		if name == "" {
			name = f.ID
		}
		parent := ""
		if strings.TrimSpace(f.ParentFolderID) != "" {
			parent = stableFolderID(p.mailboxID, f.ParentFolderID)
		}
		folder := domain.Folder{
			ID:         stableFolderID(p.mailboxID, f.ID),
			MailboxID:  p.mailboxID,
			ProviderID: f.ID,
			Name:       name,
			ParentID:   parent,
			Role:       graphRole(f.WellKnownName),
			UpdatedAt:  now,
		}
		if f.TotalItemCount != nil || f.UnreadItemCount != nil {
			folder.CountsKnown = true
			if f.TotalItemCount != nil {
				folder.TotalCount = int(*f.TotalItemCount)
			}
			if f.UnreadItemCount != nil {
				folder.UnreadCount = int(*f.UnreadItemCount)
			}
		}
		return folder
	}

	ingest := func(level []graphFolder) []graphFolder {
		sortFolders(level)
		accepted := make([]graphFolder, 0, len(level))
		for _, f := range level {
			if strings.TrimSpace(f.ID) == "" || seen[f.ID] {
				continue
			}
			if state.folders > maxFolderCount || len(result) >= maxFolderCount {
				break
			}
			seen[f.ID] = true
			result = append(result, convert(f))
			accepted = append(accepted, f)
		}
		return accepted
	}

	level := ingest(top)
	for len(level) > 0 {
		next := make([]graphFolder, 0)
		for _, parent := range level {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if parent.ChildFolderCount != nil && *parent.ChildFolderCount <= 0 {
				continue
			}
			q := url.Values{}
			q.Set("$top", "100")
			children, err := p.fetchFolderCollection(ctx, "/me/mailFolders/"+url.PathEscape(parent.ID)+"/childFolders", q, state)
			if err != nil {
				return nil, err
			}
			next = append(next, children...)
		}
		level = ingest(next)
	}
	for i := range result {
		result[i].SortOrder = i
	}
	return result, nil
}

// FolderCounts returns the mail folder list with authoritative counts.
func (p *Provider) FolderCounts(ctx context.Context) ([]domain.Folder, error) {
	return p.listFolders(ctx)
}

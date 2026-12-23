package graph

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"mail/internal/domain"
)

const (
	maxFolderPages   = 50
	maxFolderCount   = 2000
	maxFolderFetches = 2500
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

// maxSharedFolderRetries bounds how many times one caller retries after
// joining a shared traversal that failed, so a failing provider cannot cause
// a retry loop across waiters.
const maxSharedFolderRetries = 1

func sharedFolderCancelError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func cloneFolders(in []domain.Folder) []domain.Folder {
	out := make([]domain.Folder, len(in))
	copy(out, in)
	return out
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

// listFolders coalesces concurrent traversals that share one in-flight fetch.
// Completed traversals are never reused: every independent ListFolders or
// FolderCounts call fetches fresh provider counts because another client or
// process may have changed them since the previous call.
//
// A waiter's context only cancels that waiter. If a shared traversal fails
// while the waiter's context is still live, the waiter retries once as a new
// initiator; a cancellation or timeout reported by another caller's context
// never becomes the waiter's error.
func (p *Provider) listFolders(ctx context.Context) ([]domain.Folder, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sharedRetries := 0
	for {
		p.folderMu.Lock()
		if load := p.folderLoad; load != nil {
			p.folderMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-load.done:
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if load.err == nil {
				return cloneFolders(load.folders), nil
			}
			if sharedRetries >= maxSharedFolderRetries {
				if sharedFolderCancelError(load.err) {
					// Another caller's cancellation must not poison this call.
					// Run one independent, unshared traversal instead.
					return p.fetchFolders(ctx)
				}
				return nil, load.err
			}
			sharedRetries++
			continue
		}
		load := &folderLoad{done: make(chan struct{})}
		p.folderLoad = load
		p.folderMu.Unlock()

		folders, err := p.fetchFolders(ctx)

		p.folderMu.Lock()
		load.folders = folders
		load.err = err
		if p.folderLoad == load {
			p.folderLoad = nil
		}
		close(load.done)
		p.folderMu.Unlock()
		if err != nil {
			return nil, err
		}
		return folders, nil
	}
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

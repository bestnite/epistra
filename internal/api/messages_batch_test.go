package api

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
)

type batchMutationState struct {
	mu          sync.Mutex
	factories   int
	begins      int
	releases    int
	capCalls    int
	closes      int
	batchCalls  int
	batchIDs    [][]string
	batchOps    []string
	mutateCalls int
	mutateIDs   []string
}

type batchMutationProvider struct {
	domain.Provider
	state    *batchMutationState
	fail     map[string]error
	batchErr error
}

func (p *batchMutationProvider) Kind() string { return "gmail" }

func (p *batchMutationProvider) BeginSession(context.Context) (func(), error) {
	p.state.mu.Lock()
	p.state.begins++
	p.state.mu.Unlock()
	return func() {
		p.state.mu.Lock()
		p.state.releases++
		p.state.mu.Unlock()
	}, nil
}

func (p *batchMutationProvider) Capabilities(context.Context) (domain.CapabilitySet, error) {
	p.state.mu.Lock()
	p.state.capCalls++
	p.state.mu.Unlock()
	return domain.CapabilitySet{Flags: true, Junk: true, Archive: true, Trash: true, Move: true, Labels: true}, nil
}

func (p *batchMutationProvider) Mutate(_ context.Context, providerID string, _ domain.Mutation) error {
	p.state.mu.Lock()
	p.state.mutateCalls++
	p.state.mutateIDs = append(p.state.mutateIDs, providerID)
	p.state.mu.Unlock()
	return p.fail[providerID]
}

func (p *batchMutationProvider) MutateBatch(_ context.Context, providerIDs []string, m domain.Mutation) ([]error, error) {
	p.state.mu.Lock()
	p.state.batchCalls++
	p.state.batchIDs = append(p.state.batchIDs, append([]string(nil), providerIDs...))
	p.state.batchOps = append(p.state.batchOps, m.Op)
	p.state.mu.Unlock()
	if p.batchErr != nil {
		return nil, p.batchErr
	}
	results := make([]error, len(providerIDs))
	for i, id := range providerIDs {
		results[i] = p.fail[id]
	}
	return results, nil
}

func (p *batchMutationProvider) Close() error {
	p.state.mu.Lock()
	p.state.closes++
	p.state.mu.Unlock()
	return nil
}

func TestMessagesMutateBatchUsesBatchMutatorAndKeepsPerItemResults(t *testing.T) {
	e := newMailTestEnv(t)
	state := &batchMutationState{}
	fail := map[string]error{"bad": domain.Errorf(domain.ErrNotFound, "message gone")}
	factory := funcProviderFactory(func(context.Context, *domain.Mailbox) (domain.Provider, error) {
		state.mu.Lock()
		state.factories++
		state.mu.Unlock()
		return &batchMutationProvider{state: state, fail: fail}, nil
	})
	e.insertMailbox("mb_batch", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	received := time.Now().UTC().Add(-time.Hour)
	first := e.addMessage("mb_batch", "m1", "First", "Alice", "alice@example.com", "owner@example.com", nil, received, true, false)
	bad := e.addMessage("mb_batch", "bad", "Bad", "Bob", "bob@example.com", "owner@example.com", nil, received, true, false)
	last := e.addMessage("mb_batch", "m2", "Last", "Carol", "carol@example.com", "owner@example.com", nil, received, true, false)

	var srv Server
	out, err := srv.mutateMessagesWithFactory(e.ctx, e.core, factory, messagesMutateBody{
		IDs: []string{last, bad, first},
		Op:  "junk",
	})
	if err != nil {
		t.Fatalf("mutate batch: %v", err)
	}
	results := out.Body.Results
	if len(results) != 3 {
		t.Fatalf("results = %+v", results)
	}
	wantIDs := []string{last, bad, first}
	for i, row := range results {
		if row.ID != wantIDs[i] {
			t.Fatalf("result[%d].ID = %s, want %s", i, row.ID, wantIDs[i])
		}
	}
	if !results[0].OK || results[1].OK || !results[2].OK {
		t.Fatalf("batch results = %+v", results)
	}
	if results[1].Error != "not_found" || results[1].Unsupported {
		t.Fatalf("failed result = %+v, want not_found", results[1])
	}
	if _, err := e.core.Store.Messages().GetMessage(e.ctx, last); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("successful cached message error = %v, want ErrNotFound", err)
	}
	if _, err := e.core.Store.Messages().GetMessage(e.ctx, first); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("successful cached message error = %v, want ErrNotFound", err)
	}
	if _, err := e.core.Store.Messages().GetMessage(e.ctx, bad); err != nil {
		t.Fatalf("failed message must remain cached: %v", err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.batchCalls != 1 {
		t.Fatalf("batch calls = %d, want 1", state.batchCalls)
	}
	if got := strings.Join(state.batchIDs[0], ","); got != "m2,bad,m1" {
		t.Fatalf("batch provider ids = %q, want m2,bad,m1", got)
	}
	if state.batchOps[0] != "junk" {
		t.Fatalf("batch op = %q, want junk", state.batchOps[0])
	}
	if state.mutateCalls != 0 {
		t.Fatalf("per-message mutate calls = %d, want 0", state.mutateCalls)
	}
	if state.factories != 1 || state.begins != 1 || state.releases != 1 || state.capCalls != 1 || state.closes != 1 {
		t.Fatalf("lifecycle factories=%d begins=%d releases=%d caps=%d closes=%d, want 1 each",
			state.factories, state.begins, state.releases, state.capCalls, state.closes)
	}
}

func TestMessagesMutateBatchTopLevelErrorFallbackPolicy(t *testing.T) {
	for _, tc := range []struct {
		name             string
		batchErr         error
		wantMutateCalls  int
		wantOK           bool
		wantError        string
		wantCacheDeleted bool
	}{
		{
			name:             "validation error falls back per message",
			batchErr:         domain.Errorf(domain.ErrInvalid, "batch rejected"),
			wantMutateCalls:  2,
			wantOK:           true,
			wantCacheDeleted: true,
		},
		{
			name:             "rate limit is not amplified",
			batchErr:         domain.Errorf(domain.ErrRateLimited, "slow down"),
			wantMutateCalls:  0,
			wantOK:           false,
			wantError:        "rate_limited",
			wantCacheDeleted: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newMailTestEnv(t)
			state := &batchMutationState{}
			factory := funcProviderFactory(func(context.Context, *domain.Mailbox) (domain.Provider, error) {
				state.mu.Lock()
				state.factories++
				state.mu.Unlock()
				return &batchMutationProvider{state: state, batchErr: tc.batchErr}, nil
			})
			e.insertMailbox("mb_batch_err", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
			received := time.Now().UTC().Add(-time.Hour)
			first := e.addMessage("mb_batch_err", "m1", "First", "Alice", "alice@example.com", "owner@example.com", nil, received, true, false)
			second := e.addMessage("mb_batch_err", "m2", "Second", "Bob", "bob@example.com", "owner@example.com", nil, received, true, false)

			var srv Server
			out, err := srv.mutateMessagesWithFactory(e.ctx, e.core, factory, messagesMutateBody{
				IDs: []string{first, second},
				Op:  "junk",
			})
			if err != nil {
				t.Fatalf("mutate batch: %v", err)
			}
			for i, row := range out.Body.Results {
				if row.OK != tc.wantOK {
					t.Fatalf("result[%d] = %+v, want ok=%v", i, row, tc.wantOK)
				}
				if tc.wantError != "" && row.Error != tc.wantError {
					t.Fatalf("result[%d].Error = %q, want %q", i, row.Error, tc.wantError)
				}
			}
			for _, id := range []string{first, second} {
				_, err := e.core.Store.Messages().GetMessage(e.ctx, id)
				if tc.wantCacheDeleted && !errors.Is(err, domain.ErrNotFound) {
					t.Fatalf("cached message %s error = %v, want ErrNotFound", id, err)
				}
				if !tc.wantCacheDeleted && err != nil {
					t.Fatalf("cached message %s must remain: %v", id, err)
				}
			}
			state.mu.Lock()
			defer state.mu.Unlock()
			if state.batchCalls != 1 || state.mutateCalls != tc.wantMutateCalls {
				t.Fatalf("batch=%d mutate=%d, want 1/%d", state.batchCalls, state.mutateCalls, tc.wantMutateCalls)
			}
		})
	}
}

func TestMessagesMutateSingleMessageKeepsMutatePath(t *testing.T) {
	e := newMailTestEnv(t)
	state := &batchMutationState{}
	factory := funcProviderFactory(func(context.Context, *domain.Mailbox) (domain.Provider, error) {
		state.mu.Lock()
		state.factories++
		state.mu.Unlock()
		return &batchMutationProvider{state: state}, nil
	})
	e.insertMailbox("mb_single", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	received := time.Now().UTC().Add(-time.Hour)
	id := e.addMessage("mb_single", "m1", "Only", "Alice", "alice@example.com", "owner@example.com", nil, received, true, false)
	var srv Server
	out, err := srv.mutateMessagesWithFactory(e.ctx, e.core, factory, messagesMutateBody{
		IDs: []string{id},
		Op:  "read",
	})
	if err != nil {
		t.Fatalf("mutate single: %v", err)
	}
	if len(out.Body.Results) != 1 || !out.Body.Results[0].OK {
		t.Fatalf("single result = %+v", out.Body.Results)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.batchCalls != 0 || state.mutateCalls != 1 {
		t.Fatalf("single batch=%d mutate=%d, want 0/1", state.batchCalls, state.mutateCalls)
	}
}

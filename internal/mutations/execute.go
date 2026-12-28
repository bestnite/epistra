package mutations

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"mail/internal/domain"
	"mail/internal/mutationgen"
)

// SyncResult is one per-message synchronous mutation result. The shape stays
// compatible with the legacy HTTP/MCP mutation contract.
type SyncResult struct {
	ID          string `json:"id"`
	OK          bool   `json:"ok"`
	Error       string `json:"error,omitempty"`
	Unsupported bool   `json:"unsupported,omitempty"`
}

// SyncOutput is the synchronous mutation response.
type SyncOutput struct {
	Results []SyncResult
}

type execItem struct {
	index      int
	messageID  string
	providerID string
	job        *domain.MutationJob
}

// ExecuteSyncWithFactory validates and executes a mutation request
// synchronously. It is used by the legacy HTTP endpoint and MCP tools and
// shares the exact provider execution path with the background worker.
func (s *Service) ExecuteSyncWithFactory(ctx context.Context, factory ProviderSource, in Input) (*SyncOutput, error) {
	norm, fields := normalizeInput(in)
	if len(fields) > 0 {
		return nil, &domain.ValidationError{Fields: fields}
	}
	if factory == nil && s != nil && s.opts.Providers != nil {
		factory = s.opts.Providers
	}
	results := make([]SyncResult, len(norm.IDs))
	sem := make(chan struct{}, s.maxConcurrent(ctx))

	type mutationGroup struct {
		mailbox *domain.Mailbox
		items   []execItem
	}
	groupIndex := make(map[string]int)
	var groups []mutationGroup
	type mailboxLookup struct {
		mailbox *domain.Mailbox
		err     error
	}
	mailboxes := make(map[string]mailboxLookup)
	lookupMailbox := func(mailboxID string) (*domain.Mailbox, error) {
		if cached, ok := mailboxes[mailboxID]; ok {
			return cached.mailbox, cached.err
		}
		mb, err := s.opts.Store.Mailboxes().GetMailbox(ctx, mailboxID)
		mailboxes[mailboxID] = mailboxLookup{mailbox: mb, err: err}
		return mb, err
	}
	for idx, id := range norm.IDs {
		res := SyncResult{ID: id}
		mailboxID, providerID, perr := domain.ParseMessageID(id)
		if perr != nil {
			res.Error = "invalid_message_id"
			results[idx] = res
			continue
		}
		mb, err := lookupMailbox(mailboxID)
		if err != nil || mb == nil {
			if err != nil && !errors.Is(err, domain.ErrNotFound) {
				res.Error = ProviderErrorCategory(err)
			} else {
				res.Error = "mailbox_not_found"
			}
			results[idx] = res
			continue
		}
		if mb.State == domain.MailboxNeedsReauth {
			res.Error = "reauthorization_required"
			results[idx] = res
			continue
		}
		item := execItem{index: idx, messageID: id, providerID: providerID}
		if gi, exists := groupIndex[mb.ID]; exists {
			groups[gi].items = append(groups[gi].items, item)
			continue
		}
		groupIndex[mb.ID] = len(groups)
		groups = append(groups, mutationGroup{mailbox: mb, items: []execItem{item}})
	}
	var wg sync.WaitGroup
	for _, group := range groups {
		wg.Add(1)
		go func(group mutationGroup) {
			defer wg.Done()
			s.runSyncGroup(ctx, factory, group.mailbox, group.items, norm.Op, norm.FolderID, sem, results)
		}(group)
	}
	wg.Wait()
	return &SyncOutput{Results: results}, nil
}

// ExecuteProviderFolderID resolves a target folder for a mailbox using its
// cached folder list. An unknown non-empty id is treated as a provider id.
func (s *Service) ExecuteProviderFolderID(ctx context.Context, mailboxID, folderID, op string) (string, error) {
	if !NeedsFolder(op) {
		return "", nil
	}
	if stringsTrimmed(folderID) == "" {
		return "", nil
	}
	folders, err := s.opts.Store.Folders().ListFolders(ctx, mailboxID)
	if err != nil {
		return "", err
	}
	return ResolveProviderFolderID(folders, folderID), nil
}

func stringsTrimmed(v string) string {
	for len(v) > 0 && (v[0] == ' ' || v[0] == '\t' || v[0] == '\n' || v[0] == '\r') {
		v = v[1:]
	}
	for len(v) > 0 && (v[len(v)-1] == ' ' || v[len(v)-1] == '\t' || v[len(v)-1] == '\n' || v[len(v)-1] == '\r') {
		v = v[:len(v)-1]
	}
	return v
}

func (s *Service) runSyncGroup(ctx context.Context, factory ProviderSource, mb *domain.Mailbox, items []execItem, op, folderID string, sem chan struct{}, results []SyncResult) {
	if len(items) == 0 {
		return
	}
	failGroup := func(code string, unsupported bool) {
		for _, item := range items {
			results[item.index] = SyncResult{ID: item.messageID, Error: code, Unsupported: unsupported}
		}
	}
	if factory == nil {
		failGroup("unavailable", false)
		return
	}
	providerFolderID := ""
	if NeedsFolder(op) {
		folders, ferr := s.opts.Store.Folders().ListFolders(ctx, mb.ID)
		if ferr != nil {
			failGroup(ProviderErrorCategory(ferr), false)
			return
		}
		providerFolderID = ResolveProviderFolderID(folders, folderID)
		if providerFolderID == "" {
			failGroup("invalid_folder", false)
			return
		}
	}
	providerIDs := make([]string, len(items))
	for i := range items {
		providerIDs[i] = items[i].providerID
	}
	unlock := s.lockMessages(mb.ID, providerIDs)
	defer unlock()
	onOutcome := func(item execItem, err error) {
		res := SyncResult{ID: item.messageID}
		if err != nil {
			res.Error = ProviderErrorCategory(err)
			res.Unsupported = errors.Is(err, domain.ErrUnsupported)
		} else {
			s.applyConfirmed(ctx, mb.ID, string(mb.Provider), item.messageID, op, providerFolderID)
			res.OK = true
		}
		results[item.index] = res
	}
	s.executeGroupWithSem(ctx, factory, mb, items, op, providerFolderID, sem, onOutcome)
}

func (s *Service) applyConfirmed(ctx context.Context, mailboxID, providerKind, messageID, op, providerFolderID string) {
	if s == nil || s.opts.Store == nil {
		return
	}
	_ = s.opts.Store.InTx(ctx, func(st domain.Store) error {
		if err := MaintainCacheForProvider(ctx, st, providerKind, messageID, mailboxID, op, providerFolderID); err != nil {
			return err
		}
		return mutationgen.Bump(ctx, st, mailboxID)
	})
}

func (s *Service) executeGroupWithSem(ctx context.Context, factory ProviderSource, mb *domain.Mailbox, items []execItem, op, providerFolderID string, sem chan struct{}, onOutcome func(execItem, error)) {
	if len(items) == 0 {
		return
	}
	failGroup := func(err error) {
		for _, item := range items {
			onOutcome(item, err)
		}
	}
	if factory == nil {
		failGroup(domain.Errorf(domain.ErrUnavailable, "provider is unavailable"))
		return
	}
	mutation := domain.Mutation{Op: op, FolderID: providerFolderID}

	host := providerHost(mb)
	releaseLimiter := false
	if s != nil && s.opts.Limiter != nil && host != "" {
		if err := s.opts.Limiter.Acquire(ctx, host); err != nil {
			failGroup(err)
			return
		}
		releaseLimiter = true
		defer func() {
			if releaseLimiter {
				s.opts.Limiter.Release(host)
			}
		}()
	}
	sem <- struct{}{}
	setupCtx, setupCancel := s.providerOpContext(ctx, mb.ID)
	prov, err := factory.ForMailbox(setupCtx, mb)
	if err != nil {
		setupCancel()
		<-sem
		failGroup(err)
		return
	}
	if mutator, ok := prov.(domain.BatchMutator); ok && len(items) > 1 {
		defer func() {
			_ = prov.Close()
			setupCancel()
			<-sem
		}()
		s.executeBatchGroup(ctx, mb, prov, mutator, setupCtx, items, mutation, op, onOutcome)
		return
	}
	if mb.Provider == domain.ProviderIMAP || len(items) == 1 {
		defer func() {
			_ = prov.Close()
			setupCancel()
			<-sem
		}()
		s.executeSequentialGroup(ctx, mb, prov, setupCtx, items, mutation, op, onOutcome, failGroup)
		return
	}
	// Non-batch providers keep per-message concurrency and per-message
	// providers. The probe provider serves the first item; the rest create
	// their own instances under the same global concurrency limit.
	setupCancel()
	<-sem
	var itemWG sync.WaitGroup
	for i := range items {
		itemWG.Add(1)
		go func(i int, item execItem) {
			defer itemWG.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			itemSetupCtx, itemSetupCancel := s.providerOpContext(ctx, mb.ID)
			p := prov
			if i > 0 {
				var ferr error
				p, ferr = factory.ForMailbox(itemSetupCtx, mb)
				if ferr != nil {
					itemSetupCancel()
					onOutcome(item, ferr)
					return
				}
			}
			defer func() {
				_ = p.Close()
				itemSetupCancel()
			}()
			s.executeOneWithProvider(ctx, mb, p, itemSetupCtx, item, mutation, op, onOutcome)
		}(i, items[i])
	}
	itemWG.Wait()
}

func (s *Service) executeSequentialGroup(ctx context.Context, mb *domain.Mailbox, prov domain.Provider, setupCtx context.Context, items []execItem, mutation domain.Mutation, op string, onOutcome func(execItem, error), failGroup func(error)) {
	release, err := domain.BeginProviderSession(ctx, prov)
	if err != nil {
		failGroup(err)
		return
	}
	if release != nil {
		defer release()
	}
	caps, err := prov.Capabilities(setupCtx)
	if err != nil {
		if ProviderErrorCategory(err) == "provider_error" {
			err = fmt.Errorf("%w: capabilities unavailable: %v", domain.ErrUnavailable, err)
		}
		failGroup(err)
		return
	}
	if !Supported(caps, op) {
		failGroup(domain.Errorf(domain.ErrUnsupported, "operation is not supported"))
		return
	}
	for _, item := range items {
		s.executeItem(ctx, mb, prov, item, mutation, onOutcome)
	}
}

func (s *Service) executeOneWithProvider(ctx context.Context, mb *domain.Mailbox, prov domain.Provider, setupCtx context.Context, item execItem, mutation domain.Mutation, op string, onOutcome func(execItem, error)) {
	release, err := domain.BeginProviderSession(ctx, prov)
	if err != nil {
		onOutcome(item, err)
		return
	}
	if release != nil {
		defer release()
	}
	caps, err := prov.Capabilities(setupCtx)
	if err != nil {
		if ProviderErrorCategory(err) == "provider_error" {
			err = fmt.Errorf("%w: capabilities unavailable: %v", domain.ErrUnavailable, err)
		}
		onOutcome(item, err)
		return
	}
	if !Supported(caps, op) {
		onOutcome(item, domain.Errorf(domain.ErrUnsupported, "operation is not supported"))
		return
	}
	s.executeItem(ctx, mb, prov, item, mutation, onOutcome)
}

func (s *Service) executeItem(ctx context.Context, mb *domain.Mailbox, prov domain.Provider, item execItem, mutation domain.Mutation, onOutcome func(execItem, error)) {
	opCtx, cancel := s.providerOpContext(ctx, mb.ID)
	err := opCtx.Err()
	if err == nil {
		err = prov.Mutate(opCtx, item.providerID, mutation)
	}
	cancel()
	onOutcome(item, err)
}

func (s *Service) executeBatchGroup(ctx context.Context, mb *domain.Mailbox, prov domain.Provider, mutator domain.BatchMutator, setupCtx context.Context, items []execItem, mutation domain.Mutation, op string, onOutcome func(execItem, error)) {
	release, err := domain.BeginProviderSession(ctx, prov)
	if err != nil {
		for _, item := range items {
			onOutcome(item, err)
		}
		return
	}
	if release != nil {
		defer release()
	}
	caps, err := prov.Capabilities(setupCtx)
	if err != nil {
		if ProviderErrorCategory(err) == "provider_error" {
			err = fmt.Errorf("%w: capabilities unavailable: %v", domain.ErrUnavailable, err)
		}
		for _, item := range items {
			onOutcome(item, err)
		}
		return
	}
	if !Supported(caps, op) {
		for _, item := range items {
			onOutcome(item, domain.Errorf(domain.ErrUnsupported, "operation is not supported"))
		}
		return
	}
	providerIDs := make([]string, len(items))
	for i, item := range items {
		providerIDs[i] = item.providerID
	}
	opCtx, cancel := s.providerOpContext(ctx, mb.ID)
	perItem, batchErr := mutator.MutateBatch(opCtx, providerIDs, mutation)
	ctxErr := opCtx.Err()
	cancel()
	if len(perItem) == len(items) {
		for i, item := range items {
			onOutcome(item, perItem[i])
		}
		return
	}
	if ctxErr != nil {
		batchErr = ctxErr
	}
	if batchErr == nil {
		batchErr = fmt.Errorf("%w: provider batch mutation returned no results", domain.ErrUnavailable)
	}
	if mutationBatchFallbackAllowed(batchErr) {
		for _, item := range items {
			s.executeItem(ctx, mb, prov, item, mutation, onOutcome)
		}
		return
	}
	for _, item := range items {
		onOutcome(item, batchErr)
	}
}

func mutationBatchFallbackAllowed(err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return false
	case errors.Is(err, domain.ErrRateLimited), errors.Is(err, domain.ErrUnavailable):
		return false
	case errors.Is(err, domain.ErrUnauthorized), errors.Is(err, domain.ErrForbidden):
		return false
	}
	return true
}

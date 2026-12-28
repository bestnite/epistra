package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/notifications"
	"mail/internal/settings"
)

type fakeData struct {
	meta         map[string]string
	mailboxes    map[string]*domain.Mailbox
	folders      map[string][]domain.Folder
	messages     map[string]*domain.MessageMeta
	syncStates   map[string]*domain.SyncState
	arrivals     map[string]*domain.ArrivalRecord
	destinations map[string]*domain.Destination
	rules        []domain.Rule
	jobs         map[string]*domain.NotificationJob
	jobKeys      map[string]string
	links        map[string]*domain.NotifyLink
	draftIDs     map[string]bool
	uploadIDs    map[string]bool
}

type fakeStore struct {
	domain.Store
	data *fakeData
	mu   *sync.Mutex
	tx   bool
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		data: &fakeData{
			meta:         map[string]string{},
			mailboxes:    map[string]*domain.Mailbox{},
			folders:      map[string][]domain.Folder{},
			messages:     map[string]*domain.MessageMeta{},
			syncStates:   map[string]*domain.SyncState{},
			arrivals:     map[string]*domain.ArrivalRecord{},
			destinations: map[string]*domain.Destination{},
			jobs:         map[string]*domain.NotificationJob{},
			jobKeys:      map[string]string{},
			links:        map[string]*domain.NotifyLink{},
			draftIDs:     map[string]bool{"d1": true},
			uploadIDs:    map[string]bool{"u1": true},
		},
		mu: &sync.Mutex{},
	}
}

func (s *fakeStore) lock() {
	if !s.tx {
		s.mu.Lock()
	}
}

func (s *fakeStore) unlock() {
	if !s.tx {
		s.mu.Unlock()
	}
}

func (s *fakeStore) InTx(ctx context.Context, fn func(domain.Store) error) error {
	if s.tx {
		return fn(s)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := &fakeStore{data: s.data, mu: s.mu, tx: true}
	return fn(tx)
}

func (s *fakeStore) with(fn func(d *fakeData)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s.data)
}

func (s *fakeStore) Meta() domain.MetaRepo                { return fMeta{s: s} }
func (s *fakeStore) Mailboxes() domain.MailboxRepo        { return fMailboxes{s: s} }
func (s *fakeStore) Folders() domain.FolderRepo           { return fFolders{s: s} }
func (s *fakeStore) Messages() domain.MessageRepo         { return fMessages{s: s} }
func (s *fakeStore) SyncStates() domain.SyncStateRepo     { return fSyncStates{s: s} }
func (s *fakeStore) Arrivals() domain.ArrivalRepo         { return fArrivals{s: s} }
func (s *fakeStore) Destinations() domain.DestinationRepo { return fDestinations{s: s} }
func (s *fakeStore) Rules() domain.RuleRepo               { return fRules{s: s} }
func (s *fakeStore) Jobs() domain.JobRepo                 { return fJobs{s: s} }
func (s *fakeStore) Links() domain.LinkRepo               { return fLinks{s: s} }

type fMeta struct {
	domain.MetaRepo
	s *fakeStore
}

func (r fMeta) Get(ctx context.Context, key string) (string, error) {
	r.s.lock()
	defer r.s.unlock()
	v, ok := r.s.data.meta[key]
	if !ok {
		return "", domain.ErrNotFound
	}
	return v, nil
}

func (r fMeta) Set(ctx context.Context, key, value string) error {
	r.s.lock()
	defer r.s.unlock()
	r.s.data.meta[key] = value
	return nil
}

func (r fMeta) Delete(ctx context.Context, key string) error {
	r.s.lock()
	defer r.s.unlock()
	if _, ok := r.s.data.meta[key]; !ok {
		return domain.ErrNotFound
	}
	delete(r.s.data.meta, key)
	return nil
}

type fMailboxes struct {
	domain.MailboxRepo
	s *fakeStore
}

func (r fMailboxes) GetMailbox(ctx context.Context, id string) (*domain.Mailbox, error) {
	r.s.lock()
	defer r.s.unlock()
	mb, ok := r.s.data.mailboxes[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	c := *mb
	return &c, nil
}

func (r fMailboxes) ListMailboxes(ctx context.Context) ([]domain.Mailbox, error) {
	r.s.lock()
	defer r.s.unlock()
	out := make([]domain.Mailbox, 0, len(r.s.data.mailboxes))
	for _, mb := range r.s.data.mailboxes {
		out = append(out, *mb)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (r fMailboxes) UpdateMailbox(ctx context.Context, mb *domain.Mailbox) error {
	r.s.lock()
	defer r.s.unlock()
	c := *mb
	r.s.data.mailboxes[mb.ID] = &c
	return nil
}

type fFolders struct {
	domain.FolderRepo
	s *fakeStore
}

func (r fFolders) ListFolders(ctx context.Context, mailboxID string) ([]domain.Folder, error) {
	r.s.lock()
	defer r.s.unlock()
	return append([]domain.Folder(nil), r.s.data.folders[mailboxID]...), nil
}

func (r fFolders) ReplaceFolders(ctx context.Context, mailboxID string, folders []domain.Folder) error {
	r.s.lock()
	defer r.s.unlock()
	out := make([]domain.Folder, 0, len(folders))
	for _, f := range folders {
		f.MailboxID = mailboxID
		out = append(out, f)
	}
	r.s.data.folders[mailboxID] = out
	return nil
}

func (r fFolders) GetFolder(ctx context.Context, mailboxID, providerID string) (*domain.Folder, error) {
	r.s.lock()
	defer r.s.unlock()
	for i := range r.s.data.folders[mailboxID] {
		f := r.s.data.folders[mailboxID][i]
		if f.ProviderID == providerID {
			return &f, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r fFolders) UpdateFolderCounts(ctx context.Context, mailboxID, providerID string, total, unread int, countsKnown bool, updatedAt time.Time) error {
	r.s.lock()
	defer r.s.unlock()
	for i := range r.s.data.folders[mailboxID] {
		f := &r.s.data.folders[mailboxID][i]
		if f.ProviderID == providerID {
			f.TotalCount, f.UnreadCount, f.CountsKnown, f.UpdatedAt = total, unread, countsKnown, updatedAt
		}
	}
	return nil
}

func (r fFolders) AdjustFolderUnread(ctx context.Context, mailboxID, providerID string, delta int, updatedAt time.Time) error {
	return r.AdjustFolderCounts(ctx, mailboxID, providerID, delta, 0, updatedAt)
}

func (r fFolders) AdjustFolderCounts(ctx context.Context, mailboxID, providerID string, unreadDelta, totalDelta int, updatedAt time.Time) error {
	r.s.lock()
	defer r.s.unlock()
	for i := range r.s.data.folders[mailboxID] {
		f := &r.s.data.folders[mailboxID][i]
		if f.ProviderID == providerID && f.CountsKnown {
			f.UnreadCount = max(f.UnreadCount+unreadDelta, 0)
			f.TotalCount = max(f.TotalCount+totalDelta, 0)
			f.UpdatedAt = updatedAt
		}
	}
	return nil
}

func (r fFolders) DeleteFolders(ctx context.Context, mailboxID string) error {
	r.s.lock()
	defer r.s.unlock()
	delete(r.s.data.folders, mailboxID)
	return nil
}

type fMessages struct {
	domain.MessageRepo
	s *fakeStore
}

func cloneMsg(m *domain.MessageMeta) *domain.MessageMeta {
	if m == nil {
		return nil
	}
	c := *m
	c.FolderIDs = append([]string(nil), m.FolderIDs...)
	c.To = append([]domain.Address(nil), m.To...)
	c.Cc = append([]domain.Address(nil), m.Cc...)
	return &c
}

func (r fMessages) UpsertMessage(ctx context.Context, m *domain.MessageMeta) error {
	r.s.lock()
	defer r.s.unlock()
	r.s.data.messages[m.ID] = cloneMsg(m)
	return nil
}

func (r fMessages) GetMessage(ctx context.Context, id string) (*domain.MessageMeta, error) {
	r.s.lock()
	defer r.s.unlock()
	m, ok := r.s.data.messages[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return cloneMsg(m), nil
}

func (r fMessages) GetMessageByProviderID(ctx context.Context, mailboxID, providerID string) (*domain.MessageMeta, error) {
	r.s.lock()
	defer r.s.unlock()
	for _, m := range r.s.data.messages {
		if m.MailboxID == mailboxID && m.ProviderID == providerID {
			return cloneMsg(m), nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r fMessages) UpdateFlags(ctx context.Context, id string, unread, flagged bool) error {
	r.s.lock()
	defer r.s.unlock()
	m, ok := r.s.data.messages[id]
	if !ok {
		return domain.ErrNotFound
	}
	m.Unread = unread
	m.Flagged = flagged
	return nil
}

func (r fMessages) SetFolderMembership(ctx context.Context, id string, folderIDs []string) error {
	r.s.lock()
	defer r.s.unlock()
	m, ok := r.s.data.messages[id]
	if !ok {
		return domain.ErrNotFound
	}
	m.FolderIDs = append([]string(nil), folderIDs...)
	return nil
}

func (r fMessages) DeleteMessage(ctx context.Context, id string) error {
	r.s.lock()
	defer r.s.unlock()
	delete(r.s.data.messages, id)
	return nil
}

func (r fMessages) DeleteMessagesByMailbox(ctx context.Context, mailboxID string) error {
	r.s.lock()
	defer r.s.unlock()
	for id, m := range r.s.data.messages {
		if m.MailboxID == mailboxID {
			delete(r.s.data.messages, id)
		}
	}
	return nil
}

func (r fMessages) PruneMessages(ctx context.Context, mailboxID string, cutoff time.Time) (int64, error) {
	r.s.lock()
	defer r.s.unlock()
	var n int64
	for id, m := range r.s.data.messages {
		if m.MailboxID == mailboxID && m.ReceivedAt.Before(cutoff) {
			delete(r.s.data.messages, id)
			n++
		}
	}
	return n, nil
}

func (r fMessages) CountMessages(ctx context.Context, mailboxID string) (int64, error) {
	r.s.lock()
	defer r.s.unlock()
	var n int64
	for _, m := range r.s.data.messages {
		if m.MailboxID == mailboxID {
			n++
		}
	}
	return n, nil
}

func (r fMessages) ListMessages(ctx context.Context, q domain.MessageQuery) ([]domain.MessageMeta, error) {
	r.s.lock()
	defer r.s.unlock()
	out := []domain.MessageMeta{}
	for _, m := range r.s.data.messages {
		if q.MailboxID != "" && m.MailboxID != q.MailboxID {
			continue
		}
		if q.FolderID != "" && !containsString(m.FolderIDs, q.FolderID) {
			continue
		}
		if q.UnreadOnly && !m.Unread {
			continue
		}
		if !q.BeforeTime.IsZero() {
			if m.ReceivedAt.After(q.BeforeTime) || (m.ReceivedAt.Equal(q.BeforeTime) && (q.BeforeID == "" || m.ID >= q.BeforeID)) {
				continue
			}
		}
		out = append(out, *cloneMsg(m))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ReceivedAt.Equal(out[j].ReceivedAt) {
			return out[i].ReceivedAt.After(out[j].ReceivedAt)
		}
		return out[i].ID > out[j].ID
	})
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func (r fMessages) ListMessageFlags(ctx context.Context, mailboxID, folderID string) ([]domain.MessageFlagRow, error) {
	r.s.lock()
	defer r.s.unlock()
	out := []domain.MessageFlagRow{}
	for _, m := range r.s.data.messages {
		if m.MailboxID != mailboxID {
			continue
		}
		if folderID != "" && !containsString(m.FolderIDs, folderID) {
			continue
		}
		out = append(out, domain.MessageFlagRow{ID: m.ID, ProviderID: m.ProviderID, Unread: m.Unread, Flagged: m.Flagged})
	}
	return out, nil
}

type fSyncStates struct {
	domain.SyncStateRepo
	s *fakeStore
}

func syncStateKey(mailboxID, scope, folderID string) string {
	return mailboxID + "\x00" + scope + "\x00" + folderID
}

func cloneState(st *domain.SyncState) *domain.SyncState {
	if st == nil {
		return nil
	}
	c := *st
	return &c
}

func (r fSyncStates) GetSyncState(ctx context.Context, mailboxID, scope, folderID string) (*domain.SyncState, error) {
	r.s.lock()
	defer r.s.unlock()
	st, ok := r.s.data.syncStates[syncStateKey(mailboxID, scope, folderID)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return cloneState(st), nil
}

func (r fSyncStates) PutSyncState(ctx context.Context, st *domain.SyncState) error {
	r.s.lock()
	defer r.s.unlock()
	r.s.data.syncStates[syncStateKey(st.MailboxID, st.Scope, st.FolderID)] = cloneState(st)
	return nil
}

func (r fSyncStates) ListSyncStates(ctx context.Context, mailboxID string) ([]domain.SyncState, error) {
	return r.listStates(mailboxID, "")
}

func (r fSyncStates) ListInboxStates(ctx context.Context) ([]domain.SyncState, error) {
	return r.listStates("", "inbox")
}

func (r fSyncStates) listStates(mailboxID, scope string) ([]domain.SyncState, error) {
	r.s.lock()
	defer r.s.unlock()
	out := []domain.SyncState{}
	for _, st := range r.s.data.syncStates {
		if (mailboxID == "" || st.MailboxID == mailboxID) && (scope == "" || st.Scope == scope) {
			out = append(out, *cloneState(st))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Scope != out[j].Scope {
			return out[i].Scope < out[j].Scope
		}
		return out[i].FolderID < out[j].FolderID
	})
	return out, nil
}

func (r fSyncStates) DeleteSyncStates(ctx context.Context, mailboxID string) error {
	r.s.lock()
	defer r.s.unlock()
	for k, st := range r.s.data.syncStates {
		if st.MailboxID == mailboxID {
			delete(r.s.data.syncStates, k)
		}
	}
	return nil
}

type fArrivals struct {
	domain.ArrivalRepo
	s *fakeStore
}

func cloneArrival(a *domain.ArrivalRecord) *domain.ArrivalRecord {
	if a == nil {
		return nil
	}
	c := *a
	c.DestinationIDs = append([]string(nil), a.DestinationIDs...)
	c.NotificationJobIDs = append([]string(nil), a.NotificationJobIDs...)
	return &c
}

func (r fArrivals) ClaimArrival(ctx context.Context, rec *domain.ArrivalRecord) (bool, *domain.ArrivalRecord, error) {
	r.s.lock()
	defer r.s.unlock()
	key := rec.MailboxID + "\x00" + rec.ProviderID
	if existing, ok := r.s.data.arrivals[key]; ok {
		return false, cloneArrival(existing), nil
	}
	c := cloneArrival(rec)
	r.s.data.arrivals[key] = c
	return true, nil, nil
}

func (r fArrivals) InsertArrival(ctx context.Context, rec *domain.ArrivalRecord) error {
	r.s.lock()
	defer r.s.unlock()
	r.s.data.arrivals[rec.MailboxID+"\x00"+rec.ProviderID] = cloneArrival(rec)
	return nil
}

func (r fArrivals) GetArrivalByProviderID(ctx context.Context, mailboxID, providerID string) (*domain.ArrivalRecord, error) {
	r.s.lock()
	defer r.s.unlock()
	a, ok := r.s.data.arrivals[mailboxID+"\x00"+providerID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return cloneArrival(a), nil
}

func (r fArrivals) SetArrivalJobs(ctx context.Context, id string, destIDs, jobIDs []string) error {
	r.s.lock()
	defer r.s.unlock()
	for _, a := range r.s.data.arrivals {
		if a.ID == id {
			a.DestinationIDs = append([]string(nil), destIDs...)
			a.NotificationJobIDs = append([]string(nil), jobIDs...)
			return nil
		}
	}
	return domain.ErrNotFound
}

func (r fArrivals) ListArrivals(ctx context.Context, mailboxID string, limit int) ([]domain.ArrivalRecord, error) {
	r.s.lock()
	defer r.s.unlock()
	out := []domain.ArrivalRecord{}
	for _, a := range r.s.data.arrivals {
		if a.MailboxID == mailboxID {
			out = append(out, *cloneArrival(a))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r fArrivals) DeleteArrivals(ctx context.Context, mailboxID string) error {
	r.s.lock()
	defer r.s.unlock()
	for k, a := range r.s.data.arrivals {
		if a.MailboxID == mailboxID {
			delete(r.s.data.arrivals, k)
		}
	}
	return nil
}

type fDestinations struct {
	domain.DestinationRepo
	s *fakeStore
}

func cloneDest(d *domain.Destination) *domain.Destination {
	if d == nil {
		return nil
	}
	c := *d
	return &c
}

func (r fDestinations) GetDestination(ctx context.Context, id string) (*domain.Destination, error) {
	r.s.lock()
	defer r.s.unlock()
	d, ok := r.s.data.destinations[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return cloneDest(d), nil
}

func (r fDestinations) ListDestinations(ctx context.Context) ([]domain.Destination, error) {
	r.s.lock()
	defer r.s.unlock()
	out := make([]domain.Destination, 0, len(r.s.data.destinations))
	for _, d := range r.s.data.destinations {
		out = append(out, *cloneDest(d))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

type fRules struct {
	domain.RuleRepo
	s *fakeStore
}

func (r fRules) ListRules(ctx context.Context) ([]domain.Rule, error) {
	r.s.lock()
	defer r.s.unlock()
	return append([]domain.Rule(nil), r.s.data.rules...), nil
}

type fJobs struct {
	domain.JobRepo
	s *fakeStore
}

func cloneJob(j *domain.NotificationJob) *domain.NotificationJob {
	if j == nil {
		return nil
	}
	c := *j
	c.AllowedFields = append([]string(nil), j.AllowedFields...)
	c.Payload = append(json.RawMessage(nil), j.Payload...)
	return &c
}

func (r fJobs) CreateJob(ctx context.Context, j *domain.NotificationJob) (bool, error) {
	r.s.lock()
	defer r.s.unlock()
	key := j.EventID + "\x00" + j.DestinationID
	if _, exists := r.s.data.jobKeys[key]; exists {
		return false, nil
	}
	c := cloneJob(j)
	r.s.data.jobs[c.ID] = c
	r.s.data.jobKeys[key] = c.ID
	return true, nil
}

func (r fJobs) GetJob(ctx context.Context, id string) (*domain.NotificationJob, error) {
	r.s.lock()
	defer r.s.unlock()
	j, ok := r.s.data.jobs[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return cloneJob(j), nil
}

func (r fJobs) UpdateJob(ctx context.Context, j *domain.NotificationJob) error {
	r.s.lock()
	defer r.s.unlock()
	if _, ok := r.s.data.jobs[j.ID]; !ok {
		return domain.ErrNotFound
	}
	r.s.data.jobs[j.ID] = cloneJob(j)
	return nil
}

func (r fJobs) ListJobs(ctx context.Context, q domain.JobQuery) ([]domain.NotificationJob, error) {
	r.s.lock()
	defer r.s.unlock()
	statuses := map[string]bool{}
	for _, st := range q.Statuses {
		statuses[st] = true
	}
	out := []domain.NotificationJob{}
	for _, j := range r.s.data.jobs {
		if q.MailboxID != "" && j.MailboxID != q.MailboxID {
			continue
		}
		if q.DestinationID != "" && j.DestinationID != q.DestinationID {
			continue
		}
		if len(statuses) > 0 && !statuses[j.Status] {
			continue
		}
		out = append(out, *cloneJob(j))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func (r fJobs) ListDueJobs(ctx context.Context, now time.Time, limit int) ([]domain.NotificationJob, error) {
	r.s.lock()
	defer r.s.unlock()
	out := []domain.NotificationJob{}
	for _, j := range r.s.data.jobs {
		if j.Status != "pending" || j.NextAttemptAt.After(now) {
			continue
		}
		out = append(out, *cloneJob(j))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].NextAttemptAt.Equal(out[j].NextAttemptAt) {
			return out[i].NextAttemptAt.Before(out[j].NextAttemptAt)
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

type fLinks struct {
	domain.LinkRepo
	s *fakeStore
}

func (r fLinks) CreateLink(ctx context.Context, l *domain.NotifyLink) error {
	r.s.lock()
	defer r.s.unlock()
	c := *l
	r.s.data.links[l.TokenHash] = &c
	return nil
}

func (r fLinks) DeleteExpiredLinks(ctx context.Context, before time.Time) (int64, error) {
	r.s.lock()
	defer r.s.unlock()
	var n int64
	for k, l := range r.s.data.links {
		if l.ExpiresAt.Before(before) {
			delete(r.s.data.links, k)
			n++
		}
	}
	return n, nil
}

func (r fLinks) DeleteLinksByMailbox(ctx context.Context, mailboxID string) error {
	r.s.lock()
	defer r.s.unlock()
	for k, l := range r.s.data.links {
		if l.MailboxID == mailboxID {
			delete(r.s.data.links, k)
		}
	}
	return nil
}

// -- fakes for settings, clock and providers --

type fakeSyncSettings struct {
	mu       sync.Mutex
	defaults map[string]any
	global   map[string]any
	mailbox  map[string]map[string]any
}

func newFakeSyncSettings() *fakeSyncSettings {
	return &fakeSyncSettings{
		defaults: map[string]any{
			settings.KeySyncInterval:            5,
			settings.KeyScanOverlap:             5,
			settings.KeyReconcileEvery:          60,
			settings.KeyNotifyEnabled:           true,
			settings.KeyNotifyUnreadOnly:        true,
			settings.KeyNotifyFallback:          []string{},
			settings.KeyNotifyCatchUp:           24,
			settings.KeyNotifyMailboxAuthAlerts: true,
			settings.KeyMaxConcurrent:           4,
			settings.KeyMaxPerHost:              2,
			settings.KeyRequestTimeout:          20,
			settings.KeyRetryBudget:             3,
			settings.KeyHistoryRetention:        90,
			settings.KeyUploadBudgetMB:          25,
		},
		global:  map[string]any{},
		mailbox: map[string]map[string]any{},
	}
}

func (f *fakeSyncSettings) setGlobal(key string, v any) {
	f.mu.Lock()
	f.global[key] = v
	f.mu.Unlock()
}

func (f *fakeSyncSettings) setMailbox(mailboxID, key string, v any) {
	f.mu.Lock()
	if f.mailbox[mailboxID] == nil {
		f.mailbox[mailboxID] = map[string]any{}
	}
	f.mailbox[mailboxID][key] = v
	f.mu.Unlock()
}

func (f *fakeSyncSettings) raw(mailboxID, key string) (any, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if mailboxID != "" {
		if m, ok := f.mailbox[mailboxID]; ok {
			if v, ok := m[key]; ok {
				return v, true
			}
		}
	}
	if v, ok := f.global[key]; ok {
		return v, true
	}
	v, ok := f.defaults[key]
	return v, ok
}

func (f *fakeSyncSettings) Int(ctx context.Context, mailboxID, key string) (int, error) {
	v, ok := f.raw(mailboxID, key)
	if !ok {
		return 0, errors.New("missing setting " + key)
	}
	n, ok := v.(int)
	if !ok {
		return 0, errors.New("wrong type " + key)
	}
	return n, nil
}

func (f *fakeSyncSettings) Bool(ctx context.Context, mailboxID, key string) (bool, error) {
	v, ok := f.raw(mailboxID, key)
	if !ok {
		return false, errors.New("missing setting " + key)
	}
	b, ok := v.(bool)
	if !ok {
		return false, errors.New("wrong type " + key)
	}
	return b, nil
}

func (f *fakeSyncSettings) String(ctx context.Context, mailboxID, key string) (string, error) {
	v, ok := f.raw(mailboxID, key)
	if !ok {
		return "", errors.New("missing setting " + key)
	}
	s, ok := v.(string)
	if !ok {
		return "", errors.New("wrong type " + key)
	}
	return s, nil
}

func (f *fakeSyncSettings) Strings(ctx context.Context, mailboxID, key string) ([]string, error) {
	v, ok := f.raw(mailboxID, key)
	if !ok {
		return nil, errors.New("missing setting " + key)
	}
	s, ok := v.([]string)
	if !ok {
		return nil, errors.New("wrong type " + key)
	}
	return append([]string(nil), s...), nil
}

type fakeSyncClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeSyncClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeSyncClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakeProvider struct {
	mu                    sync.Mutex
	kind                  string
	folders               []domain.Folder
	listFoldersErr        error
	listFoldersHook       func(context.Context) ([]domain.Folder, error)
	boundary              json.RawMessage
	captureErr            error
	captureHook           func(context.Context, string) (json.RawMessage, error)
	syncHook              func(context.Context, domain.SyncPageRequest) (domain.SyncPageResult, error)
	listHook              func(context.Context, string, string, int) (domain.MessagePage, error)
	folderCalls           int
	boundaryCalls         int
	syncCalls             int
	listCalls             int
	flagSnapshot          domain.FolderFlagSnapshot
	flagSnapshotErr       error
	flagSnapshotHook      func(context.Context, string) (domain.FolderFlagSnapshot, error)
	flagSnapshotIfChanged func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error)
	flagSnapshotCalls     int
	flagSnapshotVersions  []string
	flagSnapshotForces    []bool
	requests              []domain.SyncPageRequest
	folderRequests        []string
	listFolderTokens      []string
	closed                bool
}

func (p *fakeProvider) FolderFlagSnapshot(ctx context.Context, folderID string) (domain.FolderFlagSnapshot, error) {
	p.mu.Lock()
	p.flagSnapshotCalls++
	hook := p.flagSnapshotHook
	snapshot := p.flagSnapshot
	err := p.flagSnapshotErr
	p.mu.Unlock()
	if hook != nil {
		return hook(ctx, folderID)
	}
	if err != nil {
		return domain.FolderFlagSnapshot{}, err
	}
	return snapshot, nil
}

func (p *fakeProvider) FolderFlagSnapshotIfChanged(ctx context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error) {
	p.mu.Lock()
	p.flagSnapshotVersions = append(p.flagSnapshotVersions, since)
	p.flagSnapshotForces = append(p.flagSnapshotForces, force)
	hook := p.flagSnapshotIfChanged
	p.mu.Unlock()
	if hook != nil {
		return hook(ctx, folderID, since, force)
	}
	snapshot, err := p.FolderFlagSnapshot(ctx, folderID)
	if err != nil {
		return domain.FolderFlagSnapshot{}, "", false, err
	}
	return snapshot, "", true, nil
}

func (p *fakeProvider) Kind() string { return p.kind }

func (p *fakeProvider) Capabilities(ctx context.Context) (domain.CapabilitySet, error) {
	return domain.CapabilitySet{Provider: p.kind}, nil
}

func (p *fakeProvider) ListFolders(ctx context.Context) ([]domain.Folder, error) {
	p.mu.Lock()
	p.folderCalls++
	p.mu.Unlock()
	if p.listFoldersHook != nil {
		return p.listFoldersHook(ctx)
	}
	if p.listFoldersErr != nil {
		return nil, p.listFoldersErr
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]domain.Folder(nil), p.folders...), nil
}

func (p *fakeProvider) CaptureBoundary(ctx context.Context, folderID string) (json.RawMessage, error) {
	p.mu.Lock()
	p.boundaryCalls++
	hook := p.captureHook
	err := p.captureErr
	boundary := append(json.RawMessage(nil), p.boundary...)
	p.mu.Unlock()
	_ = folderID
	if hook != nil {
		return hook(ctx, folderID)
	}
	if err != nil {
		return nil, err
	}
	if len(boundary) == 0 {
		boundary = json.RawMessage(`"b1"`)
	}
	return boundary, nil
}

func (p *fakeProvider) SyncPage(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	p.mu.Lock()
	p.syncCalls++
	p.requests = append(p.requests, req)
	hook := p.syncHook
	p.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	return domain.SyncPageResult{Done: true, CompletedCursor: append(json.RawMessage(nil), req.State...)}, nil
}

func (p *fakeProvider) ListFolderPage(ctx context.Context, folderID, pageToken string, limit int) (domain.MessagePage, error) {
	p.mu.Lock()
	p.listCalls++
	p.folderRequests = append(p.folderRequests, folderID)
	p.listFolderTokens = append(p.listFolderTokens, pageToken)
	hook := p.listHook
	p.mu.Unlock()
	if hook != nil {
		return hook(ctx, folderID, pageToken, limit)
	}
	return domain.MessagePage{}, nil
}

func (p *fakeProvider) ListOlder(ctx context.Context, q domain.ListOlderQuery) (domain.OlderPage, error) {
	return domain.OlderPage{}, nil
}

func (p *fakeProvider) Search(ctx context.Context, q domain.SearchQuery) (domain.SearchPage, error) {
	return domain.SearchPage{}, domain.ErrUnsupported
}
func (p *fakeProvider) FetchRaw(ctx context.Context, providerID string) ([]byte, error) {
	return nil, domain.ErrUnsupported
}
func (p *fakeProvider) FetchAttachment(ctx context.Context, providerID, partID string) ([]byte, string, error) {
	return nil, "", domain.ErrUnsupported
}
func (p *fakeProvider) Mutate(ctx context.Context, providerID string, m domain.Mutation) error {
	return domain.ErrUnsupported
}
func (p *fakeProvider) Send(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
	return domain.SendResult{}, domain.ErrUnsupported
}
func (p *fakeProvider) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	return nil
}

func (p *fakeProvider) counts() (folders, boundaries, syncs, lists int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.folderCalls, p.boundaryCalls, p.syncCalls, p.listCalls
}

func (p *fakeProvider) syncRequests() []domain.SyncPageRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]domain.SyncPageRequest(nil), p.requests...)
}

type fakeProviders struct {
	mu         sync.Mutex
	byMailbox  map[string]*fakeProvider
	factoryErr map[string]error
}

func newFakeProviders() *fakeProviders {
	return &fakeProviders{byMailbox: map[string]*fakeProvider{}, factoryErr: map[string]error{}}
}

func (p *fakeProviders) ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.factoryErr[mb.ID]; err != nil {
		return nil, err
	}
	fp := p.byMailbox[mb.ID]
	if fp == nil {
		return nil, errors.New("no fake provider for " + mb.ID)
	}
	return fp, nil
}

func (p *fakeProviders) get(mailboxID string) *fakeProvider {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.byMailbox[mailboxID]
}

// -- sync test environment --

type syncEnv struct {
	t         *testing.T
	store     *fakeStore
	settings  *fakeSyncSettings
	providers *fakeProviders
	clock     *fakeSyncClock
	notif     *notifications.Engine
	sched     *Scheduler
	broker    *events.Broker
}

type errRoundTripper struct{}

func (errRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, errors.New("test network disabled")
}

func newSyncEnv(t *testing.T) *syncEnv {
	t.Helper()
	env := &syncEnv{
		t:         t,
		store:     newFakeStore(),
		settings:  newFakeSyncSettings(),
		providers: newFakeProviders(),
		clock:     &fakeSyncClock{t: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)},
		broker:    events.New(),
	}
	notif, err := notifications.New(notifications.Options{
		Store:    env.store,
		Settings: env.settings,
		DecryptSecret: func(ciphertext string) (string, error) {
			return "{}", nil
		},
		ClientFor: func(service string, timeout time.Duration) *http.Client {
			return &http.Client{Transport: errRoundTripper{}}
		},
		ValidateEndpoint: func(ctx context.Context, service, endpoint string) error { return nil },
		Clock:            env.clock.Now,
		Jitter:           func(d time.Duration) time.Duration { return d },
		PublicBaseURL:    func() string { return "https://mail.example.test" },
	})
	if err != nil {
		t.Fatalf("notifications.New: %v", err)
	}
	env.notif = notif
	sched, err := New(Options{
		Store:         env.store,
		Settings:      env.settings,
		Providers:     env.providers,
		Notifications: notif,
		Events:        env.broker,
		Clock:         env.clock.Now,
		Jitter:        func(d time.Duration) time.Duration { return d },
	})
	if err != nil {
		t.Fatalf("sync.New: %v", err)
	}
	env.sched = sched
	return env
}

func (e *syncEnv) addMailbox(id, providerKind, host string) *domain.Mailbox {
	mb := &domain.Mailbox{
		ID:       id,
		Name:     "Mailbox " + id,
		Provider: domain.ProviderKind(providerKind),
		Email:    id + "@example.test",
		State:    domain.MailboxActive,
	}
	if domain.ProviderKind(providerKind) == domain.ProviderIMAP {
		mb.Config.IMAP = &domain.IMAPConfig{Host: host, Port: 993, TLSMode: "tls", Username: id}
	}
	e.store.with(func(d *fakeData) { d.mailboxes[id] = mb })
	fp := &fakeProvider{
		kind:    providerKind,
		folders: []domain.Folder{{ID: "fld_" + id + "_inbox", MailboxID: id, ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox}},
	}
	e.providers.mu.Lock()
	e.providers.byMailbox[id] = fp
	e.providers.mu.Unlock()
	return mb
}

func (e *syncEnv) setProvider(id string, fp *fakeProvider) {
	if fp.folders == nil {
		fp.folders = []domain.Folder{{ID: "fld_" + id + "_inbox", MailboxID: id, ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox}}
	}
	if fp.kind == "" {
		fp.kind = string(domain.ProviderIMAP)
	}
	e.providers.mu.Lock()
	e.providers.byMailbox[id] = fp
	e.providers.mu.Unlock()
}

func (e *syncEnv) addDestination(id string, enabled bool) *domain.Destination {
	d := &domain.Destination{ID: id, Name: "Dest " + id, Kind: "webhook", Enabled: enabled, PrivacyMax: "subject", Endpoint: "https://hook.example/" + id}
	e.store.with(func(data *fakeData) { data.destinations[id] = d })
	return d
}

func (e *syncEnv) setRules(rules ...domain.Rule) {
	e.store.with(func(d *fakeData) { d.rules = append([]domain.Rule(nil), rules...) })
}

func (e *syncEnv) inboxState(mailboxID string) *domain.SyncState {
	e.t.Helper()
	states, err := e.store.SyncStates().ListSyncStates(context.Background(), mailboxID)
	if err != nil {
		e.t.Fatal(err)
	}
	return findInboxState(states)
}

func (e *syncEnv) messages(mailboxID string) map[string]domain.MessageMeta {
	e.t.Helper()
	out := map[string]domain.MessageMeta{}
	e.store.with(func(d *fakeData) {
		for _, m := range d.messages {
			if m.MailboxID == mailboxID {
				out[m.ID] = *cloneMsg(m)
			}
		}
	})
	return out
}

func (e *syncEnv) jobs() []domain.NotificationJob {
	e.t.Helper()
	jobs, err := e.store.Jobs().ListJobs(context.Background(), domain.JobQuery{})
	if err != nil {
		e.t.Fatal(err)
	}
	return jobs
}

func (e *syncEnv) arrival(mailboxID, providerID string) *domain.ArrivalRecord {
	e.t.Helper()
	rec, err := e.store.Arrivals().GetArrivalByProviderID(context.Background(), mailboxID, providerID)
	if err != nil {
		e.t.Fatalf("arrival %s/%s: %v", mailboxID, providerID, err)
	}
	return rec
}

func (e *syncEnv) runDue() RunReport {
	e.t.Helper()
	rep, err := e.sched.RunDue(context.Background())
	if err != nil {
		e.t.Fatalf("RunDue: %v", err)
	}
	return rep
}

func (e *syncEnv) trigger(mailboxID string) TriggerResult {
	e.t.Helper()
	res, err := e.sched.TriggerInbox(context.Background(), mailboxID)
	if err != nil {
		e.t.Fatalf("TriggerInbox(%s): %v", mailboxID, err)
	}
	return res
}

func msgMeta(providerID, from, subject string, received time.Time, folderID string) *domain.MessageMeta {
	return &domain.MessageMeta{
		ProviderID:  providerID,
		Subject:     subject,
		FromAddress: from,
		ReceivedAt:  received,
		Unread:      true,
		FolderIDs:   []string{folderID},
	}
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func metaInt(t *testing.T, s *fakeStore, key string) (int64, bool) {
	t.Helper()
	v, err := s.Meta().Get(context.Background(), key)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return 0, false
		}
		t.Fatal(err)
	}
	var n int64
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
		t.Fatalf("meta %s=%q not int: %v", key, v, err)
	}
	return n, true
}

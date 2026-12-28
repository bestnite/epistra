package imap

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"mail/internal/domain"
)

const sessionCloseTimeout = 2 * time.Second

const (
	uidSearchWindowMin = 64
	uidSearchWindowMax = 1000

	maxSearchUIDs = 1_000_000
)

type imapSession struct {
	client  *imapclient.Client
	raw     net.Conn
	ctx     context.Context
	stop    func() bool
	cancel  context.CancelFunc
	once    sync.Once
	aborted atomic.Bool
}

func (s *imapSession) close() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		if s.client != nil {
			if !s.aborted.Load() {
				// Best effort protocol goodbye; ignore errors on a broken link.
				logoutIMAPClient(s.client)
			}
			_ = s.client.Close()
		} else if s.raw != nil {
			_ = s.raw.Close()
		}
		if s.stop != nil {
			s.stop()
		}
		if s.cancel != nil {
			s.cancel()
		}
	})
}

// logoutIMAPClient sends LOGOUT but closes the transport if the server does
// not finish the exchange promptly.
func logoutIMAPClient(client *imapclient.Client) {
	if client == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), sessionCloseTimeout)
	stop := context.AfterFunc(closeCtx, func() { _ = client.Close() })
	_ = client.Logout().Wait()
	stop()
	cancel()
}

// abort tears down the transport immediately without waiting for LOGOUT so a
// canceled operation cannot leave a persistent session blocked on I/O.
func (s *imapSession) abort() {
	if s == nil {
		return
	}
	s.aborted.Store(true)
	if s.raw != nil {
		_ = s.raw.Close()
	} else if s.client != nil {
		_ = s.client.Close()
	}
}

func normalizeIMAPError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	var ie *imap.Error
	if errors.As(err, &ie) {
		text := strings.ToLower(ie.Text)
		switch {
		case strings.Contains(text, "not supported"), strings.Contains(text, "unsupported"),
			strings.Contains(text, "unknown command"), strings.Contains(text, "not available"):
			return domain.Errorf(domain.ErrUnsupported, "imap operation is unsupported")
		case strings.Contains(text, "authentication"), strings.Contains(text, "auth"),
			strings.Contains(text, "login"), strings.Contains(text, "credentials"):
			return domain.Errorf(domain.ErrUnauthorized, "imap authentication failed")
		case strings.Contains(text, "no such"), strings.Contains(text, "does not exist"),
			strings.Contains(text, "doesn't exist"), strings.Contains(text, "non-existent"),
			strings.Contains(text, "nonexistent"), strings.Contains(text, "not found"),
			strings.Contains(text, "unknown mailbox"):
			return domain.Errorf(domain.ErrNotFound, "imap item not found")
		case strings.Contains(text, "too big"), strings.Contains(text, "too large"),
			strings.Contains(text, "limit"):
			return domain.Errorf(domain.ErrTooLarge, "imap item is too large")
		case ie.Code == imap.ResponseCodeBadCharset:
			return domain.Errorf(domain.ErrUnavailable, "imap search rejected the query charset")
		}
		return domain.Errorf(domain.ErrUnavailable, "imap request was rejected")
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return context.DeadlineExceeded
	}
	return domain.Errorf(domain.ErrUnavailable, "imap connection failed")
}

// connectIMAP dials, enforces TLS, logs in and leaves an operation-scoped
// session ready for commands. The session owns the operation context.
func (a *adapter) connectIMAP(parent context.Context) (*imapSession, error) {
	return a.connectIMAPMode(parent, false)
}

// connectPersistentIMAP performs the same TLS login but detaches the
// connection from the handshake context so an explicit BeginSession scope can
// reuse it across operations.
func (a *adapter) connectPersistentIMAP(parent context.Context) (*imapSession, error) {
	return a.connectIMAPMode(parent, true)
}

func (a *adapter) connectIMAPMode(parent context.Context, persistent bool) (*imapSession, error) {
	opCtx, cancel := a.opContext(parent)
	raw, err := a.dialRaw(opCtx, "imap", a.imapCfg.Host, a.imapCfg.Port)
	if err != nil {
		ctxErr := opCtx.Err()
		if ctxErr != nil {
			cancel()
			return nil, ctxErr
		}
		cancel()
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return nil, context.DeadlineExceeded
		}
		return nil, domain.Errorf(domain.ErrUnavailable, "imap connection failed")
	}
	stop := context.AfterFunc(opCtx, func() { _ = raw.Close() })
	if deadline, ok := opCtx.Deadline(); ok {
		_ = raw.SetDeadline(deadline)
	}
	tlsCfg := a.tlsFor(a.imapCfg.Host)
	options := &imapclient.Options{
		TLSConfig:   tlsCfg,
		WordDecoder: a.wordDecoder(),
	}

	var client *imapclient.Client
	if a.imapCfg.TLSMode == "tls" {
		tlsConn := tls.Client(raw, tlsCfg)
		if err := tlsConn.HandshakeContext(opCtx); err != nil {
			ctxErr := opCtx.Err()
			_ = raw.Close()
			stop()
			cancel()
			if ctxErr != nil {
				return nil, ctxErr
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return nil, context.DeadlineExceeded
			}
			return nil, domain.Errorf(domain.ErrUnavailable, "imap TLS handshake failed")
		}
		client = imapclient.New(tlsConn, options)
	} else {
		client, err = imapclient.NewStartTLS(raw, options)
		if err != nil {
			ctxErr := opCtx.Err()
			_ = raw.Close()
			stop()
			cancel()
			if ctxErr != nil {
				return nil, ctxErr
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return nil, context.DeadlineExceeded
			}
			return nil, domain.Errorf(domain.ErrUnavailable, "imap STARTTLS failed")
		}
	}

	if err := client.WaitGreeting(); err != nil {
		ctxErr := opCtx.Err()
		cleanupIMAPClient(client, raw, stop)
		cancel()
		if ctxErr != nil {
			return nil, ctxErr
		}
		return nil, normalizeIMAPConnectError(err)
	}
	if err := client.Login(a.imapCfg.Username, a.imapPass).Wait(); err != nil {
		ctxErr := opCtx.Err()
		cleanupIMAPClient(client, raw, stop)
		cancel()
		if ctxErr != nil {
			return nil, ctxErr
		}
		var ie *imap.Error
		if errors.As(err, &ie) {
			return nil, domain.Errorf(domain.ErrUnauthorized, "imap authentication failed")
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, context.DeadlineExceeded
		}
		return nil, domain.Errorf(domain.ErrUnauthorized, "imap authentication failed")
	}
	if persistent {
		if !stop() {
			_ = client.Close()
			cancel()
			return nil, opCtx.Err()
		}
		cancel()
		_ = raw.SetDeadline(time.Time{})
		return &imapSession{client: client, raw: raw, ctx: context.Background()}, nil
	}
	return &imapSession{client: client, raw: raw, ctx: opCtx, stop: stop, cancel: cancel}, nil
}

func normalizeIMAPConnectError(err error) error {
	var ie *imap.Error
	if errors.As(err, &ie) {
		if ie.Type == imap.StatusResponseTypeNo {
			return domain.Errorf(domain.ErrUnauthorized, "imap authentication failed")
		}
		return domain.Errorf(domain.ErrUnavailable, "imap server rejected the connection")
	}
	return domain.Errorf(domain.ErrUnavailable, "imap connection failed")
}

func cleanupIMAPClient(client *imapclient.Client, raw net.Conn, stop func() bool) {
	if client != nil {
		logoutIMAPClient(client)
		_ = client.Close()
	} else if raw != nil {
		_ = raw.Close()
	}
	if stop != nil {
		stop()
	}
}

// imapScope tracks one explicit BeginSession lifetime. Scopes are single
// level because each caller gets a fresh provider instance.
type imapScope struct {
	ctx       context.Context
	stopWatch func() bool
	sess      *imapSession
}

// BeginSession starts an optional explicit IMAP session scope. While the
// returned release function has not been called, the supported read and
// mutation methods reuse one authenticated TLS connection. A concurrent
// repeat BeginSession is rejected; release is idempotent.
func (a *adapter) BeginSession(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	a.sessionMu.Lock()
	if a.scope != nil {
		a.sessionMu.Unlock()
		return nil, domain.Errorf(domain.ErrConflict, "imap session is already active")
	}
	sess, err := a.connectPersistentIMAP(ctx)
	if err != nil {
		a.sessionMu.Unlock()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		a.sessionMu.Unlock()
		sess.close()
		return nil, err
	}
	sc := &imapScope{ctx: ctx, sess: sess}
	a.scope = sc
	sc.stopWatch = context.AfterFunc(ctx, func() { sess.abort() })
	a.sessionMu.Unlock()

	release := func() { a.closeScope(sc) }
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (a *adapter) closeScope(expect *imapScope) {
	a.sessionMu.Lock()
	sc := a.scope
	if sc == nil || (expect != nil && sc != expect) {
		a.sessionMu.Unlock()
		return
	}
	a.scope = nil
	if sc.stopWatch != nil {
		sc.stopWatch()
	}
	a.sessionMu.Unlock()
	sc.sess.close()
}

// withIMAPSession runs fn on the explicit session when one is active and
// otherwise preserves the original per-operation connection behavior.
func (a *adapter) withIMAPSession(ctx context.Context, fn func(*imapSession) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	a.sessionMu.Lock()
	sc := a.scope
	if sc == nil {
		a.sessionMu.Unlock()
		return a.withEphemeralIMAP(ctx, fn)
	}
	defer a.sessionMu.Unlock()
	if err := sc.ctx.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	shared := sc.sess
	if !imapSessionUsable(shared) {
		// A timed-out item must not poison the rest of a batch. Reconnect
		// only for a new operation, never replay a failed mutation.
		sc.stopWatch()
		shared.close()
		next, err := a.connectPersistentIMAP(ctx)
		if err != nil {
			return err
		}
		sc.sess = next
		sc.stopWatch = context.AfterFunc(sc.ctx, next.abort)
		shared = next
		if err := sc.ctx.Err(); err != nil {
			return err
		}
	}

	opCtx, cancel := a.opContext(ctx)
	defer cancel()
	stop := context.AfterFunc(opCtx, func() { shared.abort() })
	if deadline, ok := opCtx.Deadline(); ok {
		_ = shared.raw.SetDeadline(deadline)
	}
	opSess := &imapSession{client: shared.client, raw: shared.raw, ctx: opCtx}
	opErr := fn(opSess)
	stopped := stop()
	_ = shared.raw.SetDeadline(time.Time{})
	if !stopped || opCtx.Err() != nil || shouldResetIMAPSession(opErr, shared) {
		shared.abort()
		shared.close()
	}
	return opErr
}

func (a *adapter) withEphemeralIMAP(ctx context.Context, fn func(*imapSession) error) error {
	sess, err := a.connectIMAP(ctx)
	if err != nil {
		return err
	}
	defer sess.close()
	return fn(sess)
}

func imapSessionUsable(sess *imapSession) bool {
	if sess == nil || sess.client == nil || sess.aborted.Load() {
		return false
	}
	select {
	case <-sess.client.Closed():
		return false
	default:
		return true
	}
}

func shouldResetIMAPSession(err error, sess *imapSession) bool {
	if !imapSessionUsable(sess) {
		return true
	}
	if err == nil {
		return false
	}
	// Server and application rejections that leave the selected connection
	// usable should not discard a healthy persistent login.
	if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrUnsupported) ||
		errors.Is(err, domain.ErrInvalid) || errors.Is(err, domain.ErrTooLarge) ||
		errors.Is(err, domain.ErrConflict) {
		return false
	}
	return true
}

func resolveFolder(folderID string) string {
	folder := strings.TrimSpace(folderID)
	if folder == "" || strings.EqualFold(folder, "INBOX") {
		return "INBOX"
	}
	return folder
}

func (a *adapter) selectFolder(sess *imapSession, folder string, readOnly bool) (*imap.SelectData, error) {
	selected, err := sess.client.Select(folder, &imap.SelectOptions{ReadOnly: readOnly}).Wait()
	if err != nil {
		return nil, normalizeIMAPError(sess.ctx, err)
	}
	if selected == nil {
		return nil, domain.Errorf(domain.ErrUnavailable, "imap select failed")
	}
	return selected, nil
}

func (a *adapter) listFoldersOnConn(sess *imapSession) ([]domain.Folder, error) {
	data, err := sess.client.List("", "*", nil).Collect()
	if err != nil {
		return nil, normalizeIMAPError(sess.ctx, err)
	}
	return a.buildFolders(data, time.Now().UTC()), nil
}

// Capabilities reports actual server and folder support. MOVE is enabled only
// when the server advertises it; archive/trash require a mapping or a
// detected folder.
func (a *adapter) Capabilities(ctx context.Context) (domain.CapabilitySet, error) {
	var result domain.CapabilitySet
	err := a.withIMAPSession(ctx, func(sess *imapSession) error {
		base := domain.CapabilitySet{
			Provider:            string(domain.ProviderIMAP),
			Flags:               true,
			Search:              true,
			BodySearch:          true,
			OneClickUnsubscribe: true,
			ReadReceipts:        true,
			RawDownload:         true,
			MaxSendBytes:        maxSendBytes,
			Labels:              false,
		}
		caps, capErr := sess.client.Capability().Wait()
		if capErr != nil {
			if sess.ctx.Err() != nil {
				return normalizeIMAPError(sess.ctx, capErr)
			}
			caps = sess.client.Caps()
		}
		if caps != nil {
			base.Move = caps.Has(imap.CapMove)
		}

		archive := a.mappedFolder(domain.FolderArchive) != ""
		trash := a.mappedFolder(domain.FolderTrash) != ""
		junk := a.mappedFolder(domain.FolderJunk) != ""
		if !archive || !trash || !junk {
			folders, lerr := a.listFoldersOnConn(sess)
			if lerr != nil {
				if sess.ctx.Err() != nil {
					return lerr
				}
				// Conservative: leave unmapped roles disabled on a transient LIST error.
			} else {
				for _, f := range folders {
					switch f.Role {
					case domain.FolderArchive:
						archive = true
					case domain.FolderTrash:
						trash = true
					case domain.FolderJunk:
						junk = true
					}
				}
			}
		}
		base.Archive = archive
		base.Trash = trash
		base.Junk = junk
		result = base
		return nil
	})
	if err != nil {
		return domain.CapabilitySet{}, err
	}
	return result, nil
}

// ListFolders lists selectable mailboxes with deterministic IDs, role
// classification, hierarchy and per-folder STATUS counts.
func (a *adapter) ListFolders(ctx context.Context) ([]domain.Folder, error) {
	sess, err := a.connectIMAP(ctx)
	if err != nil {
		return nil, err
	}
	defer sess.close()

	folders, err := a.listFoldersOnConn(sess)
	if err != nil {
		return nil, err
	}
	for i := range folders {
		status, serr := sess.client.Status(folders[i].ProviderID, &imap.StatusOptions{
			NumMessages: true,
			NumUnseen:   true,
		}).Wait()
		if serr != nil {
			if sess.ctx.Err() != nil {
				return nil, normalizeIMAPError(sess.ctx, serr)
			}
			continue
		}
		if status == nil {
			continue
		}
		if status.NumMessages != nil {
			folders[i].TotalCount = int(*status.NumMessages)
		}
		if status.NumUnseen != nil {
			folders[i].UnreadCount = int(*status.NumUnseen)
		}
		// STATUS succeeded: counts are reported as known even if a server
		// omitted an optional item (the missing item remains zero).
		folders[i].CountsKnown = true
	}
	return folders, nil
}

type syncCursor struct {
	UIDValidity uint32 `json:"uidValidity"`
	UIDNext     uint32 `json:"uidNext"`
	Folder      string `json:"folder,omitempty"`
}

func parseSyncCursor(raw json.RawMessage) (syncCursor, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return syncCursor{}, false
	}
	var cur syncCursor
	if err := json.Unmarshal(trimmed, &cur); err != nil {
		return syncCursor{}, false
	}
	if cur.UIDNext < 1 {
		return syncCursor{}, false
	}
	return cur, true
}

func encodeSyncCursor(validity uint32, uidNext uint32, folder string) json.RawMessage {
	raw, _ := json.Marshal(syncCursor{UIDValidity: validity, UIDNext: uidNext, Folder: folder})
	return json.RawMessage(raw)
}

// CaptureBoundary records UIDVALIDITY and UIDNEXT for a folder without
// downloading messages or changing flags.
func (a *adapter) CaptureBoundary(ctx context.Context, folderID string) (json.RawMessage, error) {
	folder := resolveFolder(folderID)
	sess, err := a.connectIMAP(ctx)
	if err != nil {
		return nil, err
	}
	defer sess.close()
	selected, err := a.selectFolder(sess, folder, true)
	if err != nil {
		return nil, err
	}
	return encodeSyncCursor(selected.UIDValidity, uint32(selected.UIDNext), folder), nil
}

type pageToken struct {
	Kind    string `json:"k"`
	Before  uint32 `json:"b,omitempty"`
	After   uint32 `json:"a,omitempty"`
	Floor   uint32 `json:"m,omitempty"`
	Offset  int    `json:"o,omitempty"`
	Emitted int    `json:"e,omitempty"`
}

func encodePageToken(tok pageToken) string {
	raw, _ := json.Marshal(tok)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodePageToken(token string) (pageToken, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil {
		return pageToken{}, domain.Errorf(domain.ErrInvalid, "invalid page token")
	}
	var tok pageToken
	if err := json.Unmarshal(raw, &tok); err != nil || tok.Kind == "" || tok.Offset < 0 {
		return pageToken{}, domain.Errorf(domain.ErrInvalid, "invalid page token")
	}
	return tok, nil
}

func clampLimit(limit, fallback, max int) int {
	if limit <= 0 {
		limit = fallback
	}
	if max > 0 && limit > max {
		limit = max
	}
	return limit
}

func uidRangeSet(start, stop uint32) imap.UIDSet {
	var set imap.UIDSet
	if start >= 1 && stop >= start {
		set.AddRange(imap.UID(start), imap.UID(stop))
	}
	return set
}

func searchUIDs(sess *imapSession, criteria *imap.SearchCriteria) ([]imap.UID, error) {
	if criteria == nil {
		criteria = &imap.SearchCriteria{}
	}
	data, err := sess.client.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return nil, normalizeIMAPError(sess.ctx, err)
	}
	if data == nil || data.All == nil {
		return []imap.UID{}, nil
	}
	uidSet, ok := data.All.(imap.UIDSet)
	if !ok {
		return []imap.UID{}, nil
	}
	return expandSearchUIDs(uidSet)
}

func expandSearchUIDs(uidSet imap.UIDSet) ([]imap.UID, error) {
	var total int64
	for _, r := range uidSet {
		if r.Stop < r.Start || r.Start == 0 {
			continue
		}
		n := int64(r.Stop) - int64(r.Start) + 1
		if total+n > maxSearchUIDs {
			return nil, domain.Errorf(domain.ErrTooLarge, "imap search returned too many uids")
		}
		total += n
	}
	out := make([]imap.UID, 0, int(total))
	seen := make(map[imap.UID]bool, int(total))
	for _, r := range uidSet {
		if r.Stop < r.Start || r.Start == 0 {
			continue
		}
		for uid := r.Start; uid <= r.Stop; uid++ {
			if !seen[uid] {
				seen[uid] = true
				out = append(out, uid)
			}
			if uid == ^imap.UID(0) {
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func reverseUIDs(uids []imap.UID) []imap.UID {
	out := make([]imap.UID, len(uids))
	for i := range uids {
		out[i] = uids[len(uids)-1-i]
	}
	return out
}

func (a *adapter) fetchMetas(sess *imapSession, folder string, uidValidity uint32, orderedUIDs []imap.UID) ([]domain.MessageMeta, error) {
	if len(orderedUIDs) == 0 {
		return []domain.MessageMeta{}, nil
	}
	var set imap.UIDSet
	for _, uid := range orderedUIDs {
		set.AddNum(uid)
	}
	cmd := sess.client.Fetch(set, metadataFetchOptions())
	bufs, err := cmd.Collect()
	if err != nil {
		return nil, normalizeIMAPError(sess.ctx, err)
	}
	now := time.Now().UTC()
	byUID := make(map[imap.UID]domain.MessageMeta, len(bufs))
	for _, buf := range bufs {
		if buf == nil || buf.UID == 0 {
			continue
		}
		byUID[buf.UID] = a.metaFromBuffer(folder, uidValidity, buf, now)
	}
	out := make([]domain.MessageMeta, 0, len(orderedUIDs))
	for _, uid := range orderedUIDs {
		if meta, ok := byUID[uid]; ok {
			out = append(out, meta)
		}
	}
	return out, nil
}

func eventsFor(metas []domain.MessageMeta, kind domain.SyncEventKind, reason string) []domain.SyncEvent {
	events := make([]domain.SyncEvent, 0, len(metas))
	for i := range metas {
		m := metas[i]
		events = append(events, domain.SyncEvent{
			Kind:    kind,
			Message: &m,
			Reason:  reason,
		})
	}
	return events
}

// SyncPage implements stateless baseline and incremental UID paging using the
// durable UIDVALIDITY/UIDNEXT cursor and a per-page continuation token.
func (a *adapter) SyncPage(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	folder := resolveFolder(req.FolderID)
	state, valid := parseSyncCursor(req.State)
	if !valid {
		return domain.SyncPageResult{
			NeedRebuild:   true,
			RebuildReason: "invalid_cursor",
			Done:          true,
		}, nil
	}
	if state.Folder != "" && state.Folder != folder {
		return domain.SyncPageResult{
			NeedRebuild:   true,
			RebuildReason: "folder_changed",
			Done:          true,
		}, nil
	}

	sess, err := a.connectIMAP(ctx)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	defer sess.close()
	selected, err := a.selectFolder(sess, folder, true)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	if selected.UIDValidity != state.UIDValidity {
		return domain.SyncPageResult{
			NeedRebuild:   true,
			RebuildReason: "uidvalidity_changed",
			PossibleGap:   true,
			Done:          true,
		}, nil
	}
	if selected.UIDNext < imap.UID(state.UIDNext) {
		return domain.SyncPageResult{
			NeedRebuild:   true,
			RebuildReason: "uidnext_regressed",
			PossibleGap:   true,
			Done:          true,
		}, nil
	}

	limit := clampLimit(req.Limit, defaultPageLimit, maxPageLimit)
	var tok pageToken
	if strings.TrimSpace(req.PageToken) != "" {
		tok, err = decodePageToken(req.PageToken)
		if err != nil {
			return domain.SyncPageResult{}, err
		}
	}

	if req.Baseline {
		return a.baselinePage(sess, folder, state, tok, limit, req.Scope == domain.SyncScopeHeaders)
	}
	return a.incrementalPage(sess, folder, state, selected, tok, limit)
}

// uidSearchWindow returns a bounded UID range width for breakpoint paging so
// each page searches only the next unresolved slice of the folder.
func uidSearchWindow(limit int) int {
	if limit <= 0 {
		limit = defaultPageLimit
	}
	window := limit * 2
	if window < uidSearchWindowMin {
		window = uidSearchWindowMin
	}
	if window > uidSearchWindowMax {
		window = uidSearchWindowMax
	}
	return window
}

// collectDescendingUIDs collects up to want matching UIDs below upper
// (exclusive) down to floor (inclusive), newest first. Each iteration searches
// one bounded UID window; empty windows double to avoid scanning sparse UID
// spaces one window at a time.
func collectDescendingUIDs(sess *imapSession, base *imap.SearchCriteria, upper, floor uint32, want, window int) ([]imap.UID, error) {
	if want <= 0 || upper <= floor {
		return nil, nil
	}
	if window < 1 {
		window = 1
	}
	out := make([]imap.UID, 0, want)
	cursor := upper
	span := uint64(window)
	for len(out) < want && cursor > floor {
		low := floor
		remaining := uint64(cursor) - uint64(floor)
		if span < remaining {
			low = cursor - uint32(span)
		}
		criteria := imap.SearchCriteria{}
		if base != nil {
			criteria = *base
		}
		criteria.UID = []imap.UIDSet{uidRangeSet(low, cursor-1)}
		found, err := searchUIDs(sess, &criteria)
		if err != nil {
			return nil, err
		}
		added := 0
		for i := len(found) - 1; i >= 0 && len(out) < want; i-- {
			uid := uint32(found[i])
			if uid < low || uid >= cursor {
				continue
			}
			out = append(out, found[i])
			added++
		}
		if added == 0 {
			span *= 2
			if span > 1<<30 {
				span = 1 << 30
			}
		}
		cursor = low
	}
	return out, nil
}

// baselinePage pages a captured UID boundary newest-first. Header-index
// baselines (Scope=headers) enumerate every UID below the boundary and report
// completion only after the whole folder is covered. Inbox baselines keep the
// recent-window cap; when that cap leaves older messages behind the result is
// not reported as complete.
func (a *adapter) baselinePage(sess *imapSession, folder string, state syncCursor, tok pageToken, limit int, full bool) (domain.SyncPageResult, error) {
	before := uint32(state.UIDNext)
	emitted := 0
	if tok.Kind != "" {
		if tok.Kind != "baseline" {
			return domain.SyncPageResult{}, domain.Errorf(domain.ErrInvalid, "invalid baseline page token")
		}
		if tok.Before == 0 {
			return domain.SyncPageResult{}, domain.Errorf(domain.ErrInvalid, "invalid baseline page token")
		}
		before = tok.Before
		emitted = tok.Emitted
		if emitted < 0 {
			return domain.SyncPageResult{}, domain.Errorf(domain.ErrInvalid, "invalid baseline page token")
		}
	}
	if uint32(state.UIDNext) > 0 && before > uint32(state.UIDNext) {
		before = uint32(state.UIDNext)
	}
	capCount := baselineMaxUIDs
	if full {
		capCount = 0
	}
	res := domain.SyncPageResult{
		Events:   []domain.SyncEvent{},
		Boundary: encodeSyncCursor(state.UIDValidity, state.UIDNext, folder),
	}
	if before <= 1 || (capCount > 0 && emitted >= capCount) {
		res.Done = true
		res.CompletedCursor = encodeSyncCursor(state.UIDValidity, state.UIDNext, folder)
		return res, nil
	}
	need := limit
	if capCount > 0 && emitted+need > capCount {
		need = capCount - emitted
	}
	if need <= 0 {
		res.Done = true
		res.CompletedCursor = encodeSyncCursor(state.UIDValidity, state.UIDNext, folder)
		return res, nil
	}
	found, err := collectDescendingUIDs(sess, nil, before, 1, need+1, uidSearchWindow(limit))
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	pageUIDs := found
	if len(pageUIDs) > need {
		pageUIDs = pageUIDs[:need]
	}
	exhausted := len(found) <= need
	truncated := capCount > 0 && emitted+len(pageUIDs) >= capCount && len(found) > need
	metas, err := a.fetchMetas(sess, folder, state.UIDValidity, pageUIDs)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	res.Events = eventsFor(metas, domain.SyncEventBaseline, "baseline")
	if truncated {
		// The recent-window cap stopped before the folder was fully
		// enumerated. Done lets the inbox stream finish, but omitting the
		// completed cursor ensures a full-folder index cannot treat this as
		// complete coverage.
		res.Done = true
		return res, nil
	}
	if !exhausted && len(pageUIDs) > 0 {
		res.NextPageToken = encodePageToken(pageToken{
			Kind:    "baseline",
			Before:  uint32(pageUIDs[len(pageUIDs)-1]),
			Emitted: emitted + len(pageUIDs),
		})
		res.Done = false
		return res, nil
	}
	res.Done = true
	res.CompletedCursor = encodeSyncCursor(state.UIDValidity, state.UIDNext, folder)
	return res, nil
}

func (a *adapter) incrementalPage(sess *imapSession, folder string, state syncCursor, selected *imap.SelectData, tok pageToken, limit int) (domain.SyncPageResult, error) {
	after := uint32(0)
	if tok.Kind != "" {
		if tok.Kind != "incremental" {
			return domain.SyncPageResult{}, domain.Errorf(domain.ErrInvalid, "invalid incremental page token")
		}
		after = tok.After
		if after == 0 || after < state.UIDNext {
			return domain.SyncPageResult{}, domain.Errorf(domain.ErrInvalid, "invalid incremental page token")
		}
	}
	start := state.UIDNext
	if after > 0 {
		if after == ^uint32(0) {
			doneCursor := encodeSyncCursor(selected.UIDValidity, uint32(selected.UIDNext), folder)
			return domain.SyncPageResult{Done: true, CompletedCursor: doneCursor}, nil
		}
		start = after + 1
	}
	last := uint32(selected.UIDNext)
	if last == 0 || start >= last {
		doneCursor := encodeSyncCursor(selected.UIDValidity, uint32(selected.UIDNext), folder)
		return domain.SyncPageResult{Done: true, CompletedCursor: doneCursor}, nil
	}
	criteria := &imap.SearchCriteria{UID: []imap.UIDSet{uidRangeSet(start, last-1)}}
	found, err := searchUIDs(sess, criteria)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	uids := make([]imap.UID, 0, len(found))
	for _, uid := range found {
		if uint32(uid) < start || uint32(uid) >= last {
			continue
		}
		uids = append(uids, uid)
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })

	pageUIDs := uids
	hasMore := false
	if len(uids) > limit {
		pageUIDs = uids[:limit]
		hasMore = true
	}
	metas, err := a.fetchMetas(sess, folder, selected.UIDValidity, pageUIDs)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	res := domain.SyncPageResult{
		Events: eventsFor(metas, domain.SyncEventArrival, "new_uid"),
	}
	if hasMore && len(pageUIDs) > 0 {
		res.NextPageToken = encodePageToken(pageToken{Kind: "incremental", After: uint32(pageUIDs[len(pageUIDs)-1])})
		res.Done = false
		return res, nil
	}
	res.Done = true
	res.CompletedCursor = encodeSyncCursor(selected.UIDValidity, uint32(selected.UIDNext), folder)
	return res, nil
}

// ListFolderPage pages a folder's messages newest-first without baseline or
// arrival semantics and without changing flags.
func (a *adapter) ListFolderPage(ctx context.Context, folderID, pageTokenStr string, limit int) (domain.MessagePage, error) {
	return a.listFolderPage(ctx, folderID, pageTokenStr, limit, time.Time{})
}

// ListArchivePage pages a folder for the history download. A non-zero since
// adds an IMAP SINCE criterion with one day of slack so server date handling
// cannot exclude eligible messages; callers still filter on the exact
// received timestamp.
func (a *adapter) ListArchivePage(ctx context.Context, folderID, pageTokenStr string, limit int, since time.Time) (domain.MessagePage, error) {
	return a.listFolderPage(ctx, folderID, pageTokenStr, limit, since)
}

func (a *adapter) listFolderPage(ctx context.Context, folderID, pageTokenStr string, limit int, since time.Time) (domain.MessagePage, error) {
	folder := resolveFolder(folderID)
	limit = clampLimit(limit, defaultPageLimit, maxPageLimit)
	before := uint32(0)
	if strings.TrimSpace(pageTokenStr) != "" {
		tok, err := decodePageToken(pageTokenStr)
		if err != nil || tok.Kind != "list" || tok.Before == 0 {
			return domain.MessagePage{}, domain.Errorf(domain.ErrInvalid, "invalid list page token")
		}
		before = tok.Before
	}
	sess, err := a.connectIMAP(ctx)
	if err != nil {
		return domain.MessagePage{}, err
	}
	defer sess.close()
	selected, err := a.selectFolder(sess, folder, true)
	if err != nil {
		return domain.MessagePage{}, err
	}
	criteria := &imap.SearchCriteria{}
	if !since.IsZero() {
		criteria.Since = since.UTC().Add(-24 * time.Hour)
	}
	upper := before
	if upper == 0 {
		upper = uint32(selected.UIDNext)
	}
	candidates, err := collectDescendingUIDs(sess, criteria, upper, 1, limit+1, uidSearchWindow(limit))
	if err != nil {
		return domain.MessagePage{}, err
	}
	pageUIDs := candidates
	hasMore := false
	if len(candidates) > limit {
		pageUIDs = candidates[:limit]
		hasMore = true
	}
	metas, err := a.fetchMetas(sess, folder, selected.UIDValidity, pageUIDs)
	if err != nil {
		return domain.MessagePage{}, err
	}
	page := domain.MessagePage{
		Messages:   metas,
		TotalCount: 0,
		Partial:    false,
	}
	if since.IsZero() {
		// An unfiltered folder total comes from SELECT instead of counting all
		// matching UIDs on every page.
		page.TotalCount = int(selected.NumMessages)
	}
	if hasMore && len(pageUIDs) > 0 {
		page.NextPageToken = encodePageToken(pageToken{Kind: "list", Before: uint32(pageUIDs[len(pageUIDs)-1])})
	}
	status, serr := sess.client.Status(folder, &imap.StatusOptions{NumMessages: true, NumUnseen: true}).Wait()
	if serr != nil && sess.ctx.Err() != nil {
		return domain.MessagePage{}, normalizeIMAPError(sess.ctx, serr)
	}
	if serr == nil && status != nil && status.NumUnseen != nil {
		page.UnreadCount = int(*status.NumUnseen)
		page.CountsKnown = true
	}
	return page, nil
}

// ListOlder searches a folder for messages at or before q.Before without
// changing flags. IMAP SEARCH BEFORE has day precision, so the search window
// carries a two-day overlap and exact received times are filtered locally.
func (a *adapter) ListOlder(ctx context.Context, q domain.ListOlderQuery) (domain.OlderPage, error) {
	folder := resolveFolder(q.FolderID)
	limit := clampLimit(q.Limit, defaultPageLimit, 0)
	if limit > 200 {
		limit = 200
	}
	criteria := &imap.SearchCriteria{}
	if !q.Before.IsZero() {
		criteria.Before = q.Before.UTC().Add(48 * time.Hour)
	}
	if q.UnreadOnly {
		criteria.NotFlag = append(criteria.NotFlag, imap.FlagSeen)
	}
	if q.FlaggedOnly {
		criteria.Flag = append(criteria.Flag, imap.FlagFlagged)
	}
	sess, err := a.connectIMAP(ctx)
	if err != nil {
		return domain.OlderPage{}, err
	}
	defer sess.close()
	selected, err := a.selectFolder(sess, folder, true)
	if err != nil {
		return domain.OlderPage{}, err
	}
	uids, err := searchUIDs(sess, criteria)
	if err != nil {
		return domain.OlderPage{}, err
	}
	descending := reverseUIDs(uids)
	messages := make([]domain.MessageMeta, 0, limit)
	hasMore := false
	for start := 0; start < len(descending) && !hasMore; {
		need := limit + 1 - len(messages)
		if need < 1 {
			need = 1
		}
		if need > 100 {
			need = 100
		}
		end := start + need
		if end > len(descending) {
			end = len(descending)
		}
		metas, err := a.fetchMetas(sess, folder, selected.UIDValidity, descending[start:end])
		if err != nil {
			return domain.OlderPage{}, err
		}
		for i := range metas {
			m := metas[i]
			if !q.Before.IsZero() && m.ReceivedAt.After(q.Before) {
				continue
			}
			if q.UnreadOnly && !m.Unread {
				continue
			}
			if q.FlaggedOnly && !m.Flagged {
				continue
			}
			if len(messages) >= limit {
				hasMore = true
				break
			}
			messages = append(messages, m)
		}
		start = end
	}
	sort.SliceStable(messages, func(i, j int) bool {
		if messages[i].ReceivedAt.Equal(messages[j].ReceivedAt) {
			return messages[i].ProviderID > messages[j].ProviderID
		}
		return messages[i].ReceivedAt.After(messages[j].ReceivedAt)
	})
	return domain.OlderPage{Messages: messages, HasMore: hasMore}, nil
}

func combineSearchOr(terms []imap.SearchCriteria) imap.SearchCriteria {
	if len(terms) == 1 {
		return terms[0]
	}
	return imap.SearchCriteria{
		Or: [][2]imap.SearchCriteria{{terms[0], combineSearchOr(terms[1:])}},
	}
}

func buildConditionCriteria(conds []domain.SearchCondition, matchAny bool) (imap.SearchCriteria, []string) {
	terms := make([]imap.SearchCriteria, 0, len(conds))
	unsupported := make([]string, 0, len(conds))
	for _, cond := range conds {
		token := cond.Field + ":" + cond.Op
		var (
			term imap.SearchCriteria
			ok   bool
		)
		switch cond.Field {
		case domain.SearchFieldFrom, domain.SearchFieldTo, domain.SearchFieldCc, domain.SearchFieldSubject, domain.SearchFieldBody:
			if cond.Op != domain.SearchOpContains && cond.Op != domain.SearchOpNotContains {
				unsupported = append(unsupported, token)
				continue
			}
			base := imap.SearchCriteria{}
			if cond.Field == domain.SearchFieldBody {
				base.Body = []string{cond.Value}
			} else {
				header := map[string]string{
					domain.SearchFieldFrom:    "From",
					domain.SearchFieldTo:      "To",
					domain.SearchFieldCc:      "Cc",
					domain.SearchFieldSubject: "Subject",
				}[cond.Field]
				base.Header = []imap.SearchCriteriaHeaderField{{Key: header, Value: cond.Value}}
			}
			if cond.Op == domain.SearchOpNotContains {
				term = imap.SearchCriteria{Not: []imap.SearchCriteria{base}}
			} else {
				term = base
			}
			ok = true
		case domain.SearchFieldDate:
			day, err := domain.SearchConditionDay(cond.Value)
			if err != nil {
				unsupported = append(unsupported, token)
				continue
			}
			switch cond.Op {
			case domain.SearchOpBefore:
				term.Before = day
				ok = true
			case domain.SearchOpAfter:
				term.Since = day.Add(24 * time.Hour)
				ok = true
			default:
				unsupported = append(unsupported, token)
				continue
			}
		case domain.SearchFieldSize:
			n, err := domain.SearchConditionBytes(cond.Value)
			if err != nil {
				unsupported = append(unsupported, token)
				continue
			}
			switch cond.Op {
			case domain.SearchOpLarger:
				term.Larger = n
				ok = true
			case domain.SearchOpSmaller:
				term.Smaller = n
				ok = true
			default:
				unsupported = append(unsupported, token)
				continue
			}
		case domain.SearchFieldUnread:
			if cond.Op == domain.SearchOpIs {
				term.NotFlag = []imap.Flag{imap.FlagSeen}
				ok = true
			} else if cond.Op == domain.SearchOpIsNot {
				term.Flag = []imap.Flag{imap.FlagSeen}
				ok = true
			}
		case domain.SearchFieldFlagged:
			if cond.Op == domain.SearchOpIs {
				term.Flag = []imap.Flag{imap.FlagFlagged}
				ok = true
			} else if cond.Op == domain.SearchOpIsNot {
				term.NotFlag = []imap.Flag{imap.FlagFlagged}
				ok = true
			}
		case domain.SearchFieldAttachment:
			// IMAP SEARCH has no portable attachment predicate.
		}
		if !ok {
			unsupported = append(unsupported, token)
			continue
		}
		terms = append(terms, term)
	}
	if len(terms) == 0 {
		return imap.SearchCriteria{}, unsupported
	}
	if matchAny && len(terms) > 1 {
		return combineSearchOr(terms), unsupported
	}
	combined := imap.SearchCriteria{}
	for i := range terms {
		combined.And(&terms[i])
	}
	return combined, unsupported
}

func buildSearchCriteriaWithUnsupported(q domain.SearchQuery) (*imap.SearchCriteria, []string) {
	criteria := &imap.SearchCriteria{}
	textConds := make([]imap.SearchCriteria, 0, 5)
	addHeader := func(key, raw string) {
		if v := strings.TrimSpace(raw); v != "" {
			textConds = append(textConds, imap.SearchCriteria{
				Header: []imap.SearchCriteriaHeaderField{{Key: key, Value: v}},
			})
		}
	}
	addHeader("From", q.From)
	addHeader("To", q.To)
	addHeader("Cc", q.Cc)
	addHeader("Subject", q.Subject)
	if q.Text != "" {
		if q.Body {
			textConds = append(textConds, imap.SearchCriteria{Body: []string{q.Text}})
		} else {
			textConds = append(textConds, imap.SearchCriteria{Text: []string{q.Text}})
		}
	}
	if q.MatchAny && len(textConds) > 1 {
		combined := combineSearchOr(textConds)
		criteria.And(&combined)
	} else {
		for i := range textConds {
			criteria.And(&textConds[i])
		}
	}
	if !q.Since.IsZero() {
		criteria.Since = q.Since
	}
	if !q.Before.IsZero() {
		criteria.Before = q.Before
	}
	if q.UnreadOnly {
		criteria.NotFlag = append(criteria.NotFlag, imap.FlagSeen)
	}
	if q.FlaggedOnly {
		criteria.Flag = append(criteria.Flag, imap.FlagFlagged)
	}
	conditionCriteria, unsupported := buildConditionCriteria(q.Conditions, q.MatchAny)
	if len(q.Conditions) > 0 {
		criteria.And(&conditionCriteria)
	}
	return criteria, unsupported
}

func buildSearchCriteria(q domain.SearchQuery) *imap.SearchCriteria {
	criteria, _ := buildSearchCriteriaWithUnsupported(q)
	return criteria
}

func normalizeFolderIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		out = append(out, "INBOX")
	}
	return out
}

// Search maps structured filters to IMAP SEARCH. Multiple folder IDs are
// searched independently and merged in folder order, paged by offset; no
// filter is silently dropped. IMAP SINCE/BEFORE compare internal dates with
// day precision.
func (a *adapter) Search(ctx context.Context, q domain.SearchQuery) (domain.SearchPage, error) {
	folders := normalizeFolderIDs(q.FolderIDs)
	limit := clampLimit(q.Limit, searchPageLimit, searchPageLimit)
	offset := 0
	if strings.TrimSpace(q.PageToken) != "" {
		tok, err := decodePageToken(q.PageToken)
		if err != nil || tok.Kind != "search" {
			return domain.SearchPage{}, domain.Errorf(domain.ErrInvalid, "invalid search page token")
		}
		offset = tok.Offset
	}
	criteria, unsupported := buildSearchCriteriaWithUnsupported(q)
	partial := false
	if q.HasAttachment {
		unsupported = append(unsupported, "hasAttachment")
		partial = true
	}
	if len(unsupported) > 0 {
		partial = true
	}
	var page domain.SearchPage
	err := a.withIMAPSession(ctx, func(sess *imapSession) error {
		results := make([]domain.MessageMeta, 0, limit)
		need := limit
		skip := offset
		more := false
		for _, folder := range folders {
			selected, err := a.selectFolder(sess, folder, true)
			if err != nil {
				return err
			}
			uids, err := searchUIDs(sess, criteria)
			if err != nil {
				return err
			}
			descending := reverseUIDs(uids)
			if skip >= len(descending) {
				skip -= len(descending)
				continue
			}
			if need == 0 {
				more = true
				continue
			}
			startIdx := skip
			skip = 0
			take := len(descending) - startIdx
			if take > need {
				take = need
			}
			if take > 0 {
				pageUIDs := descending[startIdx : startIdx+take]
				metas, err := a.fetchMetas(sess, folder, selected.UIDValidity, pageUIDs)
				if err != nil {
					return err
				}
				results = append(results, metas...)
				need -= take
			}
			if len(descending) > startIdx+take {
				more = true
			}
		}
		page = domain.SearchPage{
			Messages:    results,
			Unsupported: unsupported,
			Partial:     partial,
		}
		if more {
			page.NextPageToken = encodePageToken(pageToken{Kind: "search", Offset: offset + len(results)})
		}
		return nil
	})
	if err != nil {
		return domain.SearchPage{}, err
	}
	return page, nil
}

// FetchRaw returns the original RFC 5322 bytes using BODY.PEEK[] so \Seen is
// never set. The encoded provider ID binds folder, UIDVALIDITY and UID.
func (a *adapter) FetchRaw(ctx context.Context, providerID string) ([]byte, error) {
	ref, err := decodeProviderID(providerID)
	if err != nil {
		return nil, err
	}
	var raw []byte
	err = a.withIMAPSession(ctx, func(sess *imapSession) error {
		selected, err := a.selectFolder(sess, ref.Folder, true)
		if err != nil {
			return err
		}
		if selected.UIDValidity != ref.UIDValidity {
			return domain.Errorf(domain.ErrNotFound, "message reference is no longer valid")
		}
		var set imap.UIDSet
		set.AddNum(imap.UID(ref.UID))
		section := &imap.FetchItemBodySection{Peek: true}
		options := &imap.FetchOptions{
			UID:         true,
			RFC822Size:  true,
			BodySection: []*imap.FetchItemBodySection{section},
		}
		bufs, err := sess.client.Fetch(set, options).Collect()
		if err != nil {
			return normalizeIMAPError(sess.ctx, err)
		}
		for _, buf := range bufs {
			if buf == nil || buf.UID != imap.UID(ref.UID) {
				continue
			}
			if buf.RFC822Size > maxRawBytes {
				return domain.Errorf(domain.ErrTooLarge, "message exceeds maximum raw size")
			}
			data := buf.FindBodySection(section)
			if data == nil {
				return domain.Errorf(domain.ErrNotFound, "message body not found")
			}
			if int64(len(data)) > maxRawBytes {
				return domain.Errorf(domain.ErrTooLarge, "message exceeds maximum raw size")
			}
			raw = append([]byte(nil), data...)
			return nil
		}
		return domain.Errorf(domain.ErrNotFound, "message not found")
	})
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func (a *adapter) storeFlags(sess *imapSession, set imap.UIDSet, op imap.StoreFlagsOp, flags ...imap.Flag) error {
	cmd := sess.client.Store(set, &imap.StoreFlags{Op: op, Silent: true, Flags: flags}, nil)
	if err := cmd.Close(); err != nil {
		return normalizeIMAPError(sess.ctx, err)
	}
	return nil
}

// Mutate applies supported per-message mutations without ever expunging.
// MOVE is used only when the server actually advertises MOVE; otherwise the
// mutation fails with ErrUnsupported instead of falling back to COPY+EXPUNGE.
func (a *adapter) Mutate(ctx context.Context, providerID string, m domain.Mutation) error {
	ref, err := decodeProviderID(providerID)
	if err != nil {
		return err
	}
	if err := validateIMAPMutation(m); err != nil {
		return err
	}
	return a.mutateRef(ctx, ref, m)
}

func validateIMAPMutation(m domain.Mutation) error {
	switch m.Op {
	case "read", "unread", "flag", "unflag", "move", "archive", "trash", "junk", "not_junk":
		return nil
	case "add_label", "remove_label":
		return domain.Errorf(domain.ErrUnsupported, "labels are not supported")
	default:
		return domain.Errorf(domain.ErrUnsupported, "mutation is not supported")
	}
}

func (a *adapter) mutateRef(ctx context.Context, ref msgRef, m domain.Mutation) error {
	return a.withIMAPSession(ctx, func(sess *imapSession) error {
		return a.mutateOnSession(sess, ref, m)
	})
}

func (a *adapter) mutateOnSession(sess *imapSession, ref msgRef, m domain.Mutation) error {
	dest := ""
	switch m.Op {
	case "move":
		dest = strings.TrimSpace(m.FolderID)
		if dest == "" {
			return domain.Errorf(domain.ErrInvalid, "move destination folder is required")
		}
	case "archive":
		dest = a.mappedFolder(domain.FolderArchive)
	case "trash":
		dest = a.mappedFolder(domain.FolderTrash)
	case "junk":
		dest = a.mappedFolder(domain.FolderJunk)
	case "not_junk":
		dest = a.mappedFolder(domain.FolderInbox)
		if dest == "" {
			dest = "INBOX"
		}
	}
	if (m.Op == "archive" || m.Op == "trash" || m.Op == "junk") && dest == "" {
		role := domain.FolderArchive
		if m.Op == "trash" {
			role = domain.FolderTrash
		} else if m.Op == "junk" {
			role = domain.FolderJunk
		}
		folders, lerr := a.listFoldersOnConn(sess)
		if lerr != nil {
			return lerr
		}
		for _, f := range folders {
			if f.Role == role {
				dest = f.ProviderID
				break
			}
		}
		if dest == "" {
			return domain.Errorf(domain.ErrUnsupported, "no folder is configured or detected for %s", m.Op)
		}
	}

	selected, err := a.selectFolder(sess, ref.Folder, false)
	if err != nil {
		return err
	}
	if selected.UIDValidity != ref.UIDValidity {
		return domain.Errorf(domain.ErrNotFound, "message reference is no longer valid")
	}
	var set imap.UIDSet
	set.AddNum(imap.UID(ref.UID))

	switch m.Op {
	case "read":
		return a.storeFlags(sess, set, imap.StoreFlagsAdd, imap.FlagSeen)
	case "unread":
		return a.storeFlags(sess, set, imap.StoreFlagsDel, imap.FlagSeen)
	case "flag":
		return a.storeFlags(sess, set, imap.StoreFlagsAdd, imap.FlagFlagged)
	case "unflag":
		return a.storeFlags(sess, set, imap.StoreFlagsDel, imap.FlagFlagged)
	case "move", "archive", "trash", "junk", "not_junk":
		caps, cerr := sess.client.Capability().Wait()
		if cerr != nil {
			if sess.ctx.Err() != nil {
				return normalizeIMAPError(sess.ctx, cerr)
			}
			if strings.Contains(strings.ToLower(cerr.Error()), "not supported") || strings.Contains(strings.ToLower(cerr.Error()), "unknown command") {
				return domain.Errorf(domain.ErrUnsupported, "imap server does not support MOVE")
			}
			return domain.Errorf(domain.ErrUnsupported, "imap MOVE support could not be verified")
		}
		if caps == nil || !caps.Has(imap.CapMove) {
			return domain.Errorf(domain.ErrUnsupported, "imap server does not support MOVE")
		}
		if _, err := sess.client.Move(set, dest).Wait(); err != nil {
			return normalizeIMAPError(sess.ctx, err)
		}
		return nil
	}
	return domain.Errorf(domain.ErrUnsupported, "mutation is not supported")
}

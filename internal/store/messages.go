package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"mail/internal/domain"
)

type messageRepo struct{ s *Store }

// maxStoredHeaderBytes bounds one persisted raw header block. Headers are
// normally a few KB; the cap keeps a hostile or malformed message from
// inflating the database while the full original remains available via
// FetchRaw when needed.
const maxStoredHeaderBytes = 256 << 10

const messageCols = `id, mailbox_id, provider_id, thread_id, thread_key, subject, from_name,
	from_address, reply_to, to_json, cc_json, list_id, snippet, received_ms, date_ms,
	unread, flagged, junk, phishing, has_attachments, size, cached_at`

func scanMessageBasics(row rowScanner) (*domain.MessageMeta, error) {
	var m domain.MessageMeta
	var toJSON, ccJSON string
	var receivedMS, dateMS, size, cachedMS int64
	var unread, flagged, junk, phishing, hasAttachments int64
	err := row.Scan(&m.ID, &m.MailboxID, &m.ProviderID, &m.ThreadID, &m.ThreadKey, &m.Subject,
		&m.FromName, &m.FromAddress, &m.ReplyTo, &toJSON, &ccJSON, &m.ListID,
		&m.Snippet, &receivedMS, &dateMS, &unread, &flagged, &junk, &phishing,
		&hasAttachments, &size, &cachedMS)
	if err != nil {
		return nil, mapNotFound(err)
	}
	m.ReceivedAt = fromMS(receivedMS)
	m.DateHeader = fromMS(dateMS)
	m.Unread = intBool(unread)
	m.Flagged = intBool(flagged)
	m.Junk = intBool(junk)
	m.Phishing = intBool(phishing)
	m.HasAttachments = intBool(hasAttachments)
	m.Size = size
	m.CachedAt = fromMS(cachedMS)
	m.To, err = parseSlice[domain.Address](toJSON)
	if err != nil {
		return nil, err
	}
	m.Cc, err = parseSlice[domain.Address](ccJSON)
	if err != nil {
		return nil, err
	}
	m.FolderIDs = []string{}
	return &m, nil
}

func (r *messageRepo) hydrateFolders(ctx context.Context, msgs []domain.MessageMeta) error {
	if len(msgs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(msgs))
	for i := range msgs {
		ids = append(ids, msgs[i].ID)
		msgs[i].FolderIDs = []string{}
	}
	out := make(map[string][]string, len(ids))
	const chunkSize = 400
	for start := 0; start < len(ids); start += chunkSize {
		end := start + chunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		args := stringArgs(chunk)
		rows, err := r.s.query(ctx, `SELECT message_id, folder_id FROM message_folders
			WHERE message_id IN (`+placeholders(len(chunk))+`)
			ORDER BY message_id ASC, folder_id ASC`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var messageID, folderID string
			if err := rows.Scan(&messageID, &folderID); err != nil {
				rows.Close()
				return err
			}
			out[messageID] = append(out[messageID], folderID)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		_ = rows.Close()
	}
	for i := range msgs {
		if folders, ok := out[msgs[i].ID]; ok {
			msgs[i].FolderIDs = folders
		}
	}
	return nil
}

func (r *messageRepo) upsertOne(ctx context.Context, ts *Store, m *domain.MessageMeta) error {
	if m.MailboxID == "" || m.ProviderID == "" {
		return fmt.Errorf("%w: mailbox and provider id are required", domain.ErrInvalid)
	}
	if m.ID == "" {
		m.ID = domain.MessageID(m.MailboxID, m.ProviderID)
	}
	rfcID := normalizeRFCID(m.MessageIDHeader)
	refs := mergeRFCIDs(parseRFCIDs(m.InReplyToHeader), parseRFCIDs(m.ReferencesHeader))
	filteredRefs := refs[:0]
	for _, id := range refs {
		if id != rfcID {
			filteredRefs = append(filteredRefs, id)
		}
	}
	refs = filteredRefs
	threadKey, err := r.assignThread(ctx, ts, m, rfcID, refs)
	if err != nil {
		return err
	}
	toJSON, err := jsonSlice(m.To)
	if err != nil {
		return err
	}
	ccJSON, err := jsonSlice(m.Cc)
	if err != nil {
		return err
	}
	var id string
	err = ts.queryRow(ctx, `INSERT INTO messages (
		id, mailbox_id, provider_id, thread_id, thread_key, rfc_message_id, subject, from_name, from_address,
		reply_to, to_json, cc_json, list_id, snippet, received_ms, date_ms,
		unread, flagged, junk, phishing, has_attachments, size, cached_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(mailbox_id, provider_id) DO UPDATE SET
		thread_id = excluded.thread_id,
		thread_key = excluded.thread_key,
		rfc_message_id = excluded.rfc_message_id,
		subject = excluded.subject,
		from_name = excluded.from_name,
		from_address = excluded.from_address,
		reply_to = excluded.reply_to,
		to_json = excluded.to_json,
		cc_json = excluded.cc_json,
		list_id = excluded.list_id,
		snippet = excluded.snippet,
		received_ms = excluded.received_ms,
		date_ms = excluded.date_ms,
		unread = excluded.unread,
		flagged = excluded.flagged,
		junk = excluded.junk,
		phishing = excluded.phishing,
		has_attachments = excluded.has_attachments,
		size = excluded.size,
		cached_at = excluded.cached_at
	RETURNING id`,
		m.ID, m.MailboxID, m.ProviderID, m.ThreadID, threadKey, rfcID, m.Subject, m.FromName,
		m.FromAddress, m.ReplyTo, toJSON, ccJSON, m.ListID, m.Snippet,
		ms(m.ReceivedAt), ms(m.DateHeader), boolInt(m.Unread), boolInt(m.Flagged),
		boolInt(m.Junk), boolInt(m.Phishing), boolInt(m.HasAttachments), m.Size,
		ms(m.CachedAt)).Scan(&id)
	if err != nil {
		return mapWriteError("upsert message", err)
	}
	m.ID = id
	if len(m.RawHeaders) > 0 {
		raw := m.RawHeaders
		truncated := false
		if len(raw) > maxStoredHeaderBytes {
			raw = raw[:maxStoredHeaderBytes]
			truncated = true
		}
		fetchedAt := ms(m.CachedAt)
		if fetchedAt == 0 {
			fetchedAt = ms(time.Now())
		}
		if _, err := ts.exec(ctx, `INSERT INTO message_headers (message_id, raw, size, truncated, fetched_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(message_id) DO UPDATE SET
				raw = excluded.raw,
				size = excluded.size,
				truncated = excluded.truncated,
				fetched_at = excluded.fetched_at`, id, raw, len(raw), boolInt(truncated), fetchedAt); err != nil {
			return mapWriteError("upsert message headers", err)
		}
	}
	if _, err := ts.exec(ctx, `DELETE FROM message_folders WHERE message_id = ?`, id); err != nil {
		return err
	}
	for _, folderID := range dedupeStrings(m.FolderIDs) {
		if _, err := ts.exec(ctx, `INSERT INTO message_folders (message_id, mailbox_id, folder_id)
			VALUES (?, ?, ?)`, id, m.MailboxID, folderID); err != nil {
			return mapWriteError("upsert message folder", err)
		}
	}
	if err := r.replaceMessageRefs(ctx, ts, *m, refs); err != nil {
		return err
	}
	return nil
}

// GetMessageHeaders returns the stored raw header block for a message.
func (s *Store) GetMessageHeaders(ctx context.Context, messageID string) ([]byte, bool, error) {
	var raw []byte
	var truncated int64
	if err := s.queryRow(ctx, `SELECT raw, truncated FROM message_headers WHERE message_id = ?`, messageID).Scan(&raw, &truncated); err != nil {
		return nil, false, mapNotFound(err)
	}
	return raw, truncated != 0, nil
}

// UpdateMessageHeaders stores raw headers only when the message has no stored
// header block yet or the previous block was truncated.
func (s *Store) UpdateMessageHeaders(ctx context.Context, messageID string, raw []byte) error {
	if messageID == "" || len(raw) == 0 {
		return nil
	}
	truncated := false
	if len(raw) > maxStoredHeaderBytes {
		raw = raw[:maxStoredHeaderBytes]
		truncated = true
	}
	_, err := s.exec(ctx, `INSERT INTO message_headers (message_id, raw, size, truncated, fetched_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			raw = excluded.raw,
			size = excluded.size,
			truncated = excluded.truncated,
			fetched_at = excluded.fetched_at
		WHERE message_headers.size = 0 OR message_headers.truncated = 1`,
		messageID, raw, len(raw), boolInt(truncated), ms(time.Now()))
	return err
}

func (r *messageRepo) UpsertMessage(ctx context.Context, m *domain.MessageMeta) error {
	if m == nil {
		return fmt.Errorf("%w: nil message", domain.ErrInvalid)
	}
	return r.s.withTx(ctx, func(ts *Store) error {
		ts.ensureMessageSearchIndex(ctx)
		return r.upsertOne(ctx, ts, m)
	})
}

func (r *messageRepo) UpsertMessages(ctx context.Context, msgs []domain.MessageMeta) error {
	if len(msgs) == 0 {
		return nil
	}
	return r.s.withTx(ctx, func(ts *Store) error {
		ts.ensureMessageSearchIndex(ctx)
		for i := range msgs {
			if err := r.upsertOne(ctx, ts, &msgs[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *messageRepo) GetMessage(ctx context.Context, id string) (*domain.MessageMeta, error) {
	m, err := scanMessageBasics(r.s.queryRow(ctx, `SELECT `+messageCols+` FROM messages WHERE id = ?`, id))
	if err != nil {
		return nil, err
	}
	list := []domain.MessageMeta{*m}
	if err := r.hydrateFolders(ctx, list); err != nil {
		return nil, err
	}
	return &list[0], nil
}

func (r *messageRepo) GetMessageByProviderID(ctx context.Context, mailboxID, providerID string) (*domain.MessageMeta, error) {
	m, err := scanMessageBasics(r.s.queryRow(ctx, `SELECT `+messageCols+` FROM messages
		WHERE mailbox_id = ? AND provider_id = ?`, mailboxID, providerID))
	if err != nil {
		return nil, err
	}
	list := []domain.MessageMeta{*m}
	if err := r.hydrateFolders(ctx, list); err != nil {
		return nil, err
	}
	return &list[0], nil
}

// folderFilterSubquery resolves a folder id or role to one or more folder
// membership groups and returns a subquery selecting matching message ids.
// Starting the outer query with `m.id IN (...)` lets the planner use the
// message_folders(mailbox_id, folder_id, message_id) index instead of
// evaluating correlated EXISTS clauses for every cached message, which made
// switching to an empty or sparse folder (for example Junk) scan the whole
// mailbox before returning.
func (r *messageRepo) folderFilterSubquery(ctx context.Context, q domain.MessageQuery) (string, []any, error) {
	if q.FolderID != "" {
		ids := []string{q.FolderID}
		rows, err := r.s.query(ctx, `SELECT id, provider_id FROM folders
			WHERE mailbox_id = ? AND (id = ? OR provider_id = ?)`,
			q.MailboxID, q.FolderID, q.FolderID)
		if err != nil {
			return "", nil, err
		}
		for rows.Next() {
			var id, providerID string
			if err := rows.Scan(&id, &providerID); err != nil {
				rows.Close()
				return "", nil, err
			}
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
			if providerID = strings.TrimSpace(providerID); providerID != "" {
				ids = append(ids, providerID)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", nil, err
		}
		_ = rows.Close()
		ids = dedupeStrings(ids)
		args := []any{q.MailboxID}
		for _, id := range ids {
			args = append(args, id)
		}
		return `SELECT mf.message_id FROM message_folders mf
			WHERE mf.mailbox_id = ? AND mf.folder_id IN (` + placeholders(len(ids)) + `)`, args, nil
	}
	if q.FolderRole == "" {
		return "", nil, nil
	}
	query := `SELECT mailbox_id, id, provider_id FROM folders WHERE role = ?`
	args := []any{string(q.FolderRole)}
	if q.MailboxID != "" {
		query += ` AND mailbox_id = ?`
		args = append(args, q.MailboxID)
	}
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return "", nil, err
	}
	type folderGroup struct {
		mailboxID string
		ids       []string
	}
	groupsByMailbox := make(map[string]int)
	var groups []folderGroup
	for rows.Next() {
		var mailboxID, id, providerID string
		if err := rows.Scan(&mailboxID, &id, &providerID); err != nil {
			rows.Close()
			return "", nil, err
		}
		idx, ok := groupsByMailbox[mailboxID]
		if !ok {
			idx = len(groups)
			groupsByMailbox[mailboxID] = idx
			groups = append(groups, folderGroup{mailboxID: mailboxID})
		}
		if id = strings.TrimSpace(id); id != "" {
			groups[idx].ids = append(groups[idx].ids, id)
		}
		if providerID = strings.TrimSpace(providerID); providerID != "" {
			groups[idx].ids = append(groups[idx].ids, providerID)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", nil, err
	}
	_ = rows.Close()
	if len(groups) == 0 {
		return "", nil, nil
	}
	var clauses []string
	var subArgs []any
	for _, g := range groups {
		ids := dedupeStrings(g.ids)
		if len(ids) == 0 {
			continue
		}
		clauses = append(clauses, `(mf.mailbox_id = ? AND mf.folder_id IN (`+placeholders(len(ids))+`))`)
		subArgs = append(subArgs, g.mailboxID)
		for _, id := range ids {
			subArgs = append(subArgs, id)
		}
	}
	if len(clauses) == 0 {
		return "", nil, nil
	}
	return `SELECT mf.message_id FROM message_folders mf WHERE ` + strings.Join(clauses, ` OR `), subArgs, nil
}

func (r *messageRepo) ListMessages(ctx context.Context, q domain.MessageQuery) ([]domain.MessageMeta, error) {
	if q.FolderID != "" && q.MailboxID == "" {
		return nil, fmt.Errorf("%w: folderId requires mailboxId", domain.ErrInvalid)
	}
	var where []string
	var args []any
	if q.MailboxID != "" {
		where = append(where, `m.mailbox_id = ?`)
		args = append(args, q.MailboxID)
	}
	if q.ThreadKey != "" {
		where = append(where, threadKeyExpr("m")+` = ?`)
		args = append(args, q.ThreadKey)
	}
	if q.FolderID != "" || q.FolderRole != "" {
		subquery, subArgs, err := r.folderFilterSubquery(ctx, q)
		if err != nil {
			return nil, err
		}
		if subquery == "" {
			// A role with no configured folder cannot match any message.
			return []domain.MessageMeta{}, nil
		}
		where = append(where, `m.id IN (`+subquery+`)`)
		args = append(args, subArgs...)
	}
	if q.UnreadOnly {
		where = append(where, `m.unread = 1`)
	}
	if q.FlaggedOnly {
		where = append(where, `m.flagged = 1`)
	}
	if !q.BeforeTime.IsZero() || q.BeforeID != "" {
		switch {
		case !q.BeforeTime.IsZero() && q.BeforeID != "":
			where = append(where, `(m.received_ms < ? OR (m.received_ms = ? AND m.id < ?))`)
			beforeMS := ms(q.BeforeTime)
			args = append(args, beforeMS, beforeMS, q.BeforeID)
		case !q.BeforeTime.IsZero():
			where = append(where, `m.received_ms < ?`)
			args = append(args, ms(q.BeforeTime))
		default:
			where = append(where, `m.id < ?`)
			args = append(args, q.BeforeID)
		}
	}
	baseWhere := append([]string(nil), where...)
	baseArgs := append([]any(nil), args...)
	searchFTSQuery := ""
	if q.Search != "" {
		pattern := likeContains(q.Search)
		clauses := []string{
			`LOWER(m.subject) LIKE ? ESCAPE '!'`,
			`LOWER(m.from_name) LIKE ? ESCAPE '!'`,
			`LOWER(m.from_address) LIKE ? ESCAPE '!'`,
			`LOWER(REPLACE(REPLACE(m.to_json, '"email":', ''), '"name":', '')) LIKE ? ESCAPE '!'`,
			`LOWER(REPLACE(REPLACE(m.cc_json, '"email":', ''), '"name":', '')) LIKE ? ESCAPE '!'`,
			`LOWER(m.reply_to) LIKE ? ESCAPE '!'`,
			`LOWER(m.list_id) LIKE ? ESCAPE '!'`,
			`LOWER(m.rfc_message_id) LIKE ? ESCAPE '!'`,
			`LOWER(m.snippet) LIKE ? ESCAPE '!'`,
		}
		where = append(where, `(`+strings.Join(clauses, ` OR `)+`)`)
		for range clauses {
			args = append(args, pattern)
		}
		if ftsQuery, ok := r.messageSearchCandidate(ctx, q.Search, baseWhere, baseArgs,
			messageSearchCandidateBudget(q, false)); ok {
			searchFTSQuery = ftsQuery
		}
		if searchFTSQuery == "" && r.s.postgresSearchReady() && postgresSearchQueryable(q.Search) &&
			r.postgresSearchCandidate(ctx, q.Search, baseWhere, baseArgs,
				messageSearchCandidateBudget(q, false)) {
			where = append(where, `(`+messageSearchPostgresExpr("m")+` LIKE ?)`)
			args = append(args, postgresLikeContains(q.Search))
		}
	}
	query := `SELECT ` + messageCols
	queryArgs := args
	if searchFTSQuery != "" {
		query += ` FROM (SELECT rowid FROM ` + messageSearchFTSTable +
			` WHERE ` + messageSearchFTSTable + ` MATCH ?) f
			CROSS JOIN messages m ON m.rowid = f.rowid`
		queryArgs = append([]any{searchFTSQuery}, args...)
	} else {
		query += ` FROM messages m`
	}
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY m.received_ms DESC, m.id DESC LIMIT ?`
	queryArgs = append(queryArgs, clampLimit(q.Limit))
	rows, err := r.s.query(ctx, query, queryArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.MessageMeta, 0)
	for rows.Next() {
		m, err := scanMessageBasics(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := r.hydrateFolders(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *messageRepo) UpdateFlags(ctx context.Context, id string, unread, flagged bool) error {
	res, err := r.s.exec(ctx, `UPDATE messages SET unread = ?, flagged = ? WHERE id = ?`,
		boolInt(unread), boolInt(flagged), id)
	if err != nil {
		return err
	}
	return requireAffected(res, "update message flags")
}

func (r *messageRepo) ListMessageFlags(ctx context.Context, mailboxID, folderID string) ([]domain.MessageFlagRow, error) {
	query := `SELECT m.id, m.provider_id, m.unread, m.flagged FROM messages m WHERE m.mailbox_id = ?`
	args := []any{mailboxID}
	if strings.TrimSpace(folderID) != "" {
		folderIDs := []string{folderID}
		rows, err := r.s.query(ctx, `SELECT id, provider_id FROM folders
			WHERE mailbox_id = ? AND (id = ? OR provider_id = ?)`, mailboxID, folderID, folderID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, providerID string
			if err := rows.Scan(&id, &providerID); err != nil {
				rows.Close()
				return nil, err
			}
			folderIDs = append(folderIDs, id, providerID)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		_ = rows.Close()
		folderIDs = dedupeStrings(folderIDs)
		query += ` AND m.id IN (SELECT mf.message_id FROM message_folders mf
			WHERE mf.mailbox_id = ? AND mf.folder_id IN (` + placeholders(len(folderIDs)) + `))`
		args = append(args, mailboxID)
		for _, id := range folderIDs {
			args = append(args, id)
		}
	}
	query += ` ORDER BY m.id ASC`
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.MessageFlagRow, 0)
	for rows.Next() {
		var row domain.MessageFlagRow
		var unread, flagged int64
		if err := rows.Scan(&row.ID, &row.ProviderID, &unread, &flagged); err != nil {
			return nil, err
		}
		row.Unread = intBool(unread)
		row.Flagged = intBool(flagged)
		out = append(out, row)
	}
	return out, rows.Err()
}

func (r *messageRepo) SetFolderMembership(ctx context.Context, id string, folderIDs []string) error {
	return r.s.withTx(ctx, func(ts *Store) error {
		var mailboxID string
		if err := ts.queryRow(ctx, `SELECT mailbox_id FROM messages WHERE id = ?`, id).Scan(&mailboxID); err != nil {
			return mapNotFound(err)
		}
		if _, err := ts.exec(ctx, `DELETE FROM message_folders WHERE message_id = ?`, id); err != nil {
			return err
		}
		for _, folderID := range dedupeStrings(folderIDs) {
			if _, err := ts.exec(ctx, `INSERT INTO message_folders (message_id, mailbox_id, folder_id)
				VALUES (?, ?, ?)`, id, mailboxID, folderID); err != nil {
				return mapWriteError("set message folder", err)
			}
		}
		return nil
	})
}

func (r *messageRepo) RemoveFromFolder(ctx context.Context, mailboxID, folderID string, messageIDs []string) error {
	if len(messageIDs) == 0 {
		return nil
	}
	ids := dedupeStrings(messageIDs)
	if len(ids) == 0 {
		return nil
	}
	folderMatches := []string{folderID}
	var localID, providerID string
	err := r.s.queryRow(ctx, `SELECT id, provider_id FROM folders
		WHERE mailbox_id = ? AND (id = ? OR provider_id = ?) LIMIT 1`,
		mailboxID, folderID, folderID).Scan(&localID, &providerID)
	if err == nil {
		folderMatches = dedupeStrings([]string{localID, providerID, folderID})
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	args := []any{mailboxID}
	args = append(args, stringArgs(ids)...)
	args = append(args, stringArgs(folderMatches)...)
	query := `DELETE FROM message_folders WHERE mailbox_id = ?
		AND message_id IN (` + placeholders(len(ids)) + `)
		AND folder_id IN (` + placeholders(len(folderMatches)) + `)`
	_, err = r.s.exec(ctx, query, args...)
	return err
}

func (r *messageRepo) DeleteMessage(ctx context.Context, id string) error {
	return r.s.withTx(ctx, func(ts *Store) error {
		if _, err := ts.exec(ctx, `DELETE FROM ai_summaries WHERE message_id = ?`, id); err != nil {
			return err
		}
		res, err := ts.exec(ctx, `DELETE FROM messages WHERE id = ?`, id)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		r.recordMessageSearchDeletes(ctx, ts, affected)
		return nil
	})
}

func (r *messageRepo) DeleteMessagesByMailbox(ctx context.Context, mailboxID string) error {
	return r.s.withTx(ctx, func(ts *Store) error {
		if _, err := ts.exec(ctx, `DELETE FROM ai_summaries WHERE mailbox_id = ?`, mailboxID); err != nil {
			return err
		}
		res, err := ts.exec(ctx, `DELETE FROM messages WHERE mailbox_id = ?`, mailboxID)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		r.recordMessageSearchDeletes(ctx, ts, affected)
		return nil
	})
}

func (r *messageRepo) PruneMessages(ctx context.Context, mailboxID string, cutoff time.Time) (int64, error) {
	cutoffMS := ms(cutoff)
	var deleted int64
	err := r.s.withTx(ctx, func(ts *Store) error {
		var res sql.Result
		var err error
		if mailboxID == "" {
			res, err = ts.exec(ctx, `DELETE FROM messages WHERE received_ms < ?
				AND NOT EXISTS (SELECT 1 FROM content_jobs cj
					WHERE cj.message_id = messages.id AND cj.source = 'archive')`, cutoffMS)
		} else {
			res, err = ts.exec(ctx, `DELETE FROM messages WHERE mailbox_id = ? AND received_ms < ?
				AND NOT EXISTS (SELECT 1 FROM content_jobs cj
					WHERE cj.message_id = messages.id AND cj.source = 'archive')`, mailboxID, cutoffMS)
		}
		if err != nil {
			return err
		}
		deleted, err = res.RowsAffected()
		if err != nil {
			return err
		}
		// Pruned messages can carry summaries; remove rows whose message is
		// gone so stale AI output does not outlive the retention window.
		if mailboxID == "" {
			_, err = ts.exec(ctx, `DELETE FROM ai_summaries WHERE message_id NOT IN (SELECT id FROM messages)`)
		} else {
			_, err = ts.exec(ctx, `DELETE FROM ai_summaries WHERE mailbox_id = ? AND message_id NOT IN (SELECT id FROM messages)`, mailboxID)
		}
		if err != nil {
			return err
		}
		r.recordMessageSearchDeletes(ctx, ts, deleted)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

func (r *messageRepo) CountMessages(ctx context.Context, mailboxID string) (int64, error) {
	var count int64
	var err error
	if mailboxID == "" {
		err = r.s.queryRow(ctx, `SELECT COUNT(*) FROM messages`).Scan(&count)
	} else {
		err = r.s.queryRow(ctx, `SELECT COUNT(*) FROM messages WHERE mailbox_id = ?`, mailboxID).Scan(&count)
	}
	return count, err
}

// batchINChunk bounds IN-list parameters for bulk reader queries. Both SQLite
// and PostgreSQL accept larger lists, but a small fixed chunk keeps statement
// text and parameter counts predictable.
const batchINChunk = 200

// CredentialMailboxIDs implements domain.MailboxBatchReader. It selects only
// mailbox identifiers so credential ciphertext never leaves the database.
func (s *Store) CredentialMailboxIDs(ctx context.Context, mailboxIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(mailboxIDs))
	ids := dedupeStrings(mailboxIDs)
	for start := 0; start < len(ids); start += batchINChunk {
		end := start + batchINChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		rows, err := s.query(ctx, `SELECT mailbox_id FROM mailbox_credentials
			WHERE mailbox_id IN (`+placeholders(len(chunk))+`)`, stringArgs(chunk)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

// ListFoldersByMailbox implements domain.MailboxBatchReader.
func (s *Store) ListFoldersByMailbox(ctx context.Context, mailboxIDs []string) (map[string][]domain.Folder, error) {
	out := make(map[string][]domain.Folder, len(mailboxIDs))
	ids := dedupeStrings(mailboxIDs)
	for start := 0; start < len(ids); start += batchINChunk {
		end := start + batchINChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		rows, err := s.query(ctx, `SELECT `+folderCols+` FROM folders
			WHERE mailbox_id IN (`+placeholders(len(chunk))+`)
			ORDER BY mailbox_id ASC, sort_order ASC, provider_id ASC, id ASC`, stringArgs(chunk)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			f, err := scanFolder(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[f.MailboxID] = append(out[f.MailboxID], *f)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

// MetaKeysByPrefix implements domain.MetaKeyReader. The meta table is small,
// so one prefix predicate per key with an explicit Go-side prefix check keeps
// exact case semantics on both SQLite and PostgreSQL.
func (s *Store) MetaKeysByPrefix(ctx context.Context, prefixes []string) (map[string]bool, error) {
	out := make(map[string]bool)
	cleaned := make([]string, 0, len(prefixes))
	var clauses []string
	var args []any
	for _, prefix := range prefixes {
		if prefix == "" {
			continue
		}
		cleaned = append(cleaned, prefix)
		clauses = append(clauses, `"key" LIKE ? ESCAPE '!'`)
		args = append(args, escapeLike(prefix)+"%")
	}
	if len(clauses) == 0 {
		return out, nil
	}
	rows, err := s.query(ctx, `SELECT "key" FROM meta WHERE `+strings.Join(clauses, ` OR `), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		for _, prefix := range cleaned {
			if strings.HasPrefix(key, prefix) {
				out[key] = true
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

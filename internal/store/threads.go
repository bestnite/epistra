package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"mail/internal/domain"
)

// threadKeySQL returns the effective thread key for a message. Rows created
// before the threading migration were backfilled, so the fallback is only a
// safety net for rows inserted without going through upsertOne.
const threadKeySQL = `COALESCE(NULLIF(m.thread_key, ''), 'm:' || m.id)`

// normalizeRFCID canonicalizes one RFC 5322 message identifier to the form
// <id-without-brackets>. Whitespace and control characters are stripped.
func normalizeRFCID(raw string) string {
	ids := parseRFCIDs(raw)
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// parseRFCIDs extracts message identifiers in order. References and
// In-Reply-To contain angle-bracketed identifiers; bare values are accepted as
// a fallback for non-conforming mail.
func parseRFCIDs(raw string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(v string) {
		v = strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f || r == ' ' || r == '\t' || r == '\r' || r == '\n' {
				return -1
			}
			return r
		}, strings.TrimSpace(v))
		v = strings.Trim(v, "<>")
		if v == "" {
			return
		}
		id := "<" + v + ">"
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	rest := raw
	found := false
	for {
		start := strings.IndexByte(rest, '<')
		if start < 0 {
			break
		}
		end := strings.IndexByte(rest[start+1:], '>')
		if end < 0 {
			break
		}
		found = true
		add(rest[start+1 : start+1+end])
		rest = rest[start+1+end+1:]
	}
	if !found {
		add(raw)
	}
	return out
}

func mergeRFCIDs(groups ...[]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, group := range groups {
		for _, id := range group {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func threadKeyRank(key string) int {
	switch {
	case strings.HasPrefix(key, "p:"):
		return 0
	case strings.HasPrefix(key, "r:"):
		return 1
	default:
		return 2
	}
}

// chooseThreadKey picks one representative from a set of linked thread keys.
// Provider thread IDs win over RFC-derived keys, then merge-free message keys;
// ties break lexicographically so every insertion order converges to the same
// representative.
func chooseThreadKey(keys []string) string {
	best := ""
	for _, key := range keys {
		if key == "" {
			continue
		}
		if best == "" {
			best = key
			continue
		}
		rk, rb := threadKeyRank(key), threadKeyRank(best)
		if rk < rb || (rk == rb && key < best) {
			best = key
		}
	}
	return best
}

// threadCandidateKeys collects existing thread keys that a message links to
// through its provider thread ID, its own Message-ID, any referenced
// Message-ID, or other cached messages that reference one of those IDs.
func (r *messageRepo) threadCandidateKeys(ctx context.Context, ts *Store, mailboxID, providerThread, rfcID string, refs []string, excludeID string) ([]string, error) {
	keys := map[string]bool{}
	addRows := func(query string, args ...any) error {
		rows, err := ts.query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			if key = strings.TrimSpace(key); key != "" {
				keys[key] = true
			}
		}
		return rows.Err()
	}
	if providerThread != "" {
		if err := addRows(`SELECT DISTINCT thread_key FROM messages
			WHERE mailbox_id = ? AND thread_id = ? AND thread_key <> '' AND id <> ?`,
			mailboxID, providerThread, excludeID); err != nil {
			return nil, err
		}
	}
	lookupIDs := mergeRFCIDs([]string{rfcID}, refs)
	for len(lookupIDs) > 0 {
		chunk := lookupIDs
		if len(chunk) > 200 {
			chunk = lookupIDs[:200]
		}
		lookupIDs = lookupIDs[len(chunk):]
		args := []any{mailboxID, excludeID}
		for _, id := range chunk {
			args = append(args, id)
		}
		ph := placeholders(len(chunk))
		if err := addRows(`SELECT DISTINCT thread_key FROM messages
			WHERE mailbox_id = ? AND id <> ? AND thread_key <> ''
			AND rfc_message_id IN (`+ph+`)`, args...); err != nil {
			return nil, err
		}
		if err := addRows(`SELECT DISTINCT m.thread_key FROM message_refs rf
			JOIN messages m ON m.id = rf.message_id
			WHERE rf.mailbox_id = ? AND m.id <> ? AND m.thread_key <> ''
			AND rf.ref_id IN (`+ph+`)`, args...); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(keys))
	for key := range keys {
		out = append(out, key)
	}
	return out, nil
}

// assignThread computes thread_key for m inside the upsert transaction and
// merges every existing group linked to it.
func (r *messageRepo) assignThread(ctx context.Context, ts *Store, m *domain.MessageMeta, rfcID string, refs []string) (string, error) {
	providerThread := strings.TrimSpace(m.ThreadID)
	var oldKey string
	if err := ts.queryRow(ctx, `SELECT thread_key FROM messages
		WHERE mailbox_id = ? AND provider_id = ?`, m.MailboxID, m.ProviderID).Scan(&oldKey); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	candidates, err := r.threadCandidateKeys(ctx, ts, m.MailboxID, providerThread, rfcID, refs, m.ID)
	if err != nil {
		return "", err
	}
	desired := "m:" + m.ID
	if providerThread != "" {
		desired = "p:" + providerThread
	} else if rfcID != "" {
		desired = "r:" + rfcID
	}
	candidates = append(candidates, desired)
	if oldKey = strings.TrimSpace(oldKey); oldKey != "" {
		candidates = append(candidates, oldKey)
	}
	canonical := chooseThreadKey(candidates)
	if canonical == "" {
		canonical = desired
	}
	other := make([]string, 0, len(candidates))
	seen := map[string]bool{}
	for _, key := range candidates {
		if key == "" || key == canonical || seen[key] {
			continue
		}
		seen[key] = true
		other = append(other, key)
	}
	if len(other) > 0 {
		args := []any{canonical, m.MailboxID}
		for _, key := range other {
			args = append(args, key)
		}
		if _, err := ts.exec(ctx, `UPDATE messages SET thread_key = ?
			WHERE mailbox_id = ? AND thread_key IN (`+placeholders(len(other))+`)`, args...); err != nil {
			return "", mapWriteError("merge message threads", err)
		}
	}
	m.ThreadKey = canonical
	return canonical, nil
}

func (r *messageRepo) replaceMessageRefs(ctx context.Context, ts *Store, m domain.MessageMeta, refs []string) error {
	if _, err := ts.exec(ctx, `DELETE FROM message_refs WHERE message_id = ?`, m.ID); err != nil {
		return err
	}
	for _, ref := range refs {
		if _, err := ts.exec(ctx, `INSERT INTO message_refs (mailbox_id, ref_id, message_id)
			VALUES (?, ?, ?)`, m.MailboxID, ref, m.ID); err != nil {
			return mapWriteError("upsert message reference", err)
		}
	}
	return nil
}

// baseMessageWhere builds the scope predicates shared by flat and threaded
// message queries: mailbox and folder membership only.
func (r *messageRepo) baseMessageWhere(ctx context.Context, q domain.MessageQuery) ([]string, []any, error) {
	if q.FolderID != "" && q.MailboxID == "" {
		return nil, nil, fmt.Errorf("%w: folderId requires mailboxId", domain.ErrInvalid)
	}
	var where []string
	var args []any
	if q.MailboxID != "" {
		where = append(where, `m.mailbox_id = ?`)
		args = append(args, q.MailboxID)
	}
	if q.ThreadKey != "" {
		where = append(where, threadKeySQL+` = ?`)
		args = append(args, q.ThreadKey)
	}
	if q.FolderID != "" || q.FolderRole != "" {
		subquery, subArgs, err := r.folderFilterSubquery(ctx, q)
		if err != nil {
			return nil, nil, err
		}
		if subquery == "" {
			return nil, nil, nil
		}
		where = append(where, `m.id IN (`+subquery+`)`)
		args = append(args, subArgs...)
	}
	return where, args, nil
}

func appendMessageFilters(where []string, args []any, q domain.MessageQuery) ([]string, []any) {
	if q.UnreadOnly {
		where = append(where, `m.unread = 1`)
	}
	if q.FlaggedOnly {
		where = append(where, `m.flagged = 1`)
	}
	if q.Search != "" {
		pattern := likeContains(q.Search)
		clauses := []string{
			`LOWER(m.subject) LIKE ? ESCAPE '!'`,
			`LOWER(m.from_name) LIKE ? ESCAPE '!'`,
			`LOWER(m.from_address) LIKE ? ESCAPE '!'`,
			`LOWER(REPLACE(REPLACE(m.to_json, '"email":', ''), '"name":', '')) LIKE ? ESCAPE '!'`,
			`LOWER(REPLACE(REPLACE(m.cc_json, '"email":', ''), '"name":', '')) LIKE ? ESCAPE '!'`,
			`LOWER(m.snippet) LIKE ? ESCAPE '!'`,
		}
		where = append(where, `(`+strings.Join(clauses, ` OR `)+`)`)
		for range clauses {
			args = append(args, pattern)
		}
	}
	return where, args
}

func appendMessageCursor(where []string, args []any, q domain.MessageQuery) ([]string, []any) {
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
	return where, args
}

type threadLatestRow struct {
	id         string
	mailboxID  string
	threadKey  string
	receivedMS int64
}

// ListThreads returns one page of conversations ordered by the newest
// matching message in each thread. Every thread contains all cached messages
// in the same folder scope (oldest first), so read/filtered replies remain
// visible inside the thread.
func (r *messageRepo) ListThreads(ctx context.Context, q domain.MessageQuery) ([]domain.MessageThread, error) {
	baseWhere, baseArgs, err := r.baseMessageWhere(ctx, q)
	if err != nil {
		return nil, err
	}
	// An unresolved role/folder has no base subquery rows and cannot match.
	if q.FolderID != "" || q.FolderRole != "" {
		sub, _, serr := r.folderFilterSubquery(ctx, q)
		if serr != nil {
			return nil, serr
		}
		if sub == "" {
			return []domain.MessageThread{}, nil
		}
	}
	matchWhere, matchArgs := appendMessageFilters(append([]string(nil), baseWhere...), append([]any(nil), baseArgs...), q)
	scope := ""
	if len(matchWhere) > 0 {
		scope = ` WHERE ` + strings.Join(matchWhere, ` AND `)
	}
	// The window ranks all matching messages before the cursor predicate is
	// applied, so a thread's page position is always defined by its newest
	// matching message and older pages never split a thread.
	cursorFilter := ""
	cursorArgs := []any{}
	switch {
	case !q.BeforeTime.IsZero() && q.BeforeID != "":
		cursorFilter = ` AND (received_ms < ? OR (received_ms = ? AND id < ?))`
		beforeMS := ms(q.BeforeTime)
		cursorArgs = append(cursorArgs, beforeMS, beforeMS, q.BeforeID)
	case !q.BeforeTime.IsZero():
		cursorFilter = ` AND received_ms < ?`
		cursorArgs = append(cursorArgs, ms(q.BeforeTime))
	case q.BeforeID != "":
		cursorFilter = ` AND id < ?`
		cursorArgs = append(cursorArgs, q.BeforeID)
	}
	query := `SELECT id, mailbox_id, thread_key, received_ms FROM (
		SELECT m.id AS id, m.mailbox_id AS mailbox_id, ` + threadKeySQL + ` AS thread_key,
			m.received_ms AS received_ms,
			ROW_NUMBER() OVER (PARTITION BY m.mailbox_id, ` + threadKeySQL + `
		ORDER BY m.received_ms DESC, m.id DESC) AS rn
		FROM messages m` + scope + `
	) ranked WHERE rn = 1` + cursorFilter + `
	ORDER BY received_ms DESC, id DESC LIMIT ?`
	args := append(append(matchArgs, cursorArgs...), clampLimit(q.Limit))
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var latest []threadLatestRow
	for rows.Next() {
		var row threadLatestRow
		if err := rows.Scan(&row.id, &row.mailboxID, &row.threadKey, &row.receivedMS); err != nil {
			rows.Close()
			return nil, err
		}
		latest = append(latest, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(latest) == 0 {
		return []domain.MessageThread{}, nil
	}
	// Fetch all cached members of the selected threads in the same base scope.
	memberWhere := append([]string(nil), baseWhere...)
	memberArgs := append([]any(nil), baseArgs...)
	var pairClauses []string
	for _, item := range latest {
		pairClauses = append(pairClauses, `(m.mailbox_id = ? AND `+threadKeySQL+` = ?)`)
		memberArgs = append(memberArgs, item.mailboxID, item.threadKey)
	}
	memberWhere = append(memberWhere, `(`+strings.Join(pairClauses, ` OR `)+`)`)
	memberQuery := `SELECT ` + messageCols + ` FROM messages m WHERE ` + strings.Join(memberWhere, ` AND `) +
		` ORDER BY m.mailbox_id ASC, ` + threadKeySQL + ` ASC, m.received_ms ASC, m.id ASC`
	memberRows, err := r.s.query(ctx, memberQuery, memberArgs...)
	if err != nil {
		return nil, err
	}
	defer memberRows.Close()
	byKey := map[string][]domain.MessageMeta{}
	for memberRows.Next() {
		m, err := scanMessageBasics(memberRows)
		if err != nil {
			return nil, err
		}
		key := m.MailboxID + "\x00" + m.ThreadKey
		byKey[key] = append(byKey[key], *m)
	}
	if err := memberRows.Err(); err != nil {
		return nil, err
	}
	_ = memberRows.Close()
	all := make([]domain.MessageMeta, 0)
	for _, item := range latest {
		all = append(all, byKey[item.mailboxID+"\x00"+item.threadKey]...)
	}
	if err := r.hydrateFolders(ctx, all); err != nil {
		return nil, err
	}
	hydrated := make(map[string]domain.MessageMeta, len(all))
	for _, m := range all {
		hydrated[m.ID] = m
	}
	out := make([]domain.MessageThread, 0, len(latest))
	for _, item := range latest {
		raw := byKey[item.mailboxID+"\x00"+item.threadKey]
		msgs := make([]domain.MessageMeta, 0, len(raw))
		for _, m := range raw {
			msgs = append(msgs, hydrated[m.ID])
		}
		out = append(out, domain.MessageThread{
			MailboxID: item.mailboxID,
			ThreadKey: item.threadKey,
			LatestID:  item.id,
			LatestAt:  fromMS(item.receivedMS),
			Messages:  msgs,
		})
	}
	return out, nil
}

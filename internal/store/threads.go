package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"mail/internal/domain"
)

// threadKeyExpr returns the effective thread key expression for a message
// alias. Rows created before the threading migration were backfilled, so the
// fallback is only a safety net for rows inserted without going through
// upsertOne.
func threadKeyExpr(alias string) string {
	return `COALESCE(NULLIF(` + alias + `.thread_key, ''), 'm:' || ` + alias + `.id)`
}

// effectiveThreadKey mirrors threadKeyExpr in Go for member grouping.
func effectiveThreadKey(threadKey, id string) string {
	if threadKey != "" {
		return threadKey
	}
	return "m:" + id
}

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

// messageBaseScope builds the scope predicates shared by flat and threaded
// message queries: mailbox, thread key and folder membership only.
func messageBaseScope(where []string, args []any, q domain.MessageQuery, alias, folderSub string, folderArgs []any) ([]string, []any) {
	if q.MailboxID != "" {
		where = append(where, alias+`.mailbox_id = ?`)
		args = append(args, q.MailboxID)
	}
	if q.ThreadKey != "" {
		where = append(where, threadKeyExpr(alias)+` = ?`)
		args = append(args, q.ThreadKey)
	}
	if folderSub != "" {
		where = append(where, alias+`.id IN (`+folderSub+`)`)
		args = append(args, folderArgs...)
	}
	return where, args
}

func appendMessageFilters(where []string, args []any, q domain.MessageQuery, alias string) ([]string, []any) {
	prefix := alias + "."
	if q.UnreadOnly {
		where = append(where, prefix+`unread = 1`)
	}
	if q.FlaggedOnly {
		where = append(where, prefix+`flagged = 1`)
	}
	if q.Search != "" {
		pattern := likeContains(q.Search)
		clauses := []string{
			`LOWER(` + prefix + `subject) LIKE ? ESCAPE '!'`,
			`LOWER(` + prefix + `from_name) LIKE ? ESCAPE '!'`,
			`LOWER(` + prefix + `from_address) LIKE ? ESCAPE '!'`,
			`LOWER(REPLACE(REPLACE(` + prefix + `to_json, '"email":', ''), '"name":', '')) LIKE ? ESCAPE '!'`,
			`LOWER(REPLACE(REPLACE(` + prefix + `cc_json, '"email":', ''), '"name":', '')) LIKE ? ESCAPE '!'`,
			`LOWER(` + prefix + `snippet) LIKE ? ESCAPE '!'`,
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
	if q.FolderID != "" && q.MailboxID == "" {
		return nil, fmt.Errorf("%w: folderId requires mailboxId", domain.ErrInvalid)
	}
	// A role/folder without any configured folder has no base subquery rows
	// and cannot match.
	folderSub := ""
	var folderArgs []any
	if q.FolderID != "" || q.FolderRole != "" {
		sub, subArgs, err := r.folderFilterSubquery(ctx, q)
		if err != nil {
			return nil, err
		}
		if sub == "" {
			return []domain.MessageThread{}, nil
		}
		folderSub = sub
		folderArgs = subArgs
	}
	baseWhere, baseArgs := messageBaseScope(nil, nil, q, "m", folderSub, folderArgs)
	matchWhere, matchArgs := appendMessageFilters(append([]string(nil), baseWhere...), append([]any(nil), baseArgs...), q, "m")
	searchFTSQuery := ""
	if q.Search != "" {
		if ftsQuery, ok := r.messageSearchCandidate(ctx, q.Search, baseWhere, baseArgs,
			messageSearchCandidateBudget(q, true)); ok {
			searchFTSQuery = ftsQuery
		}
	}
	// Select the newest matching message per thread without ranking every
	// matching message. A message is a thread's page representative when no
	// newer matching message shares its effective thread key. The outer lookup
	// can use the received-order or FTS candidate path, the correlated checks
	// can use the thread index and primary-key fallback, and the cursor still
	// applies to the representative so pages never split a thread.
	existsBaseWhere, existsBaseArgs := messageBaseScope(nil, nil, q, "n", folderSub, folderArgs)
	existsBaseWhere, existsBaseArgs = appendMessageFilters(existsBaseWhere, existsBaseArgs, q, "n")
	if q.MailboxID == "" {
		existsBaseWhere = append(existsBaseWhere, `n.mailbox_id = m.mailbox_id`)
	}
	existsBaseWhere = append(existsBaseWhere,
		`(n.received_ms > m.received_ms OR (n.received_ms = m.received_ms AND n.id > m.id))`)
	// A message shares m's effective thread when its stored key equals the
	// effective key, or when an empty stored key falls back to "m:<id>" that
	// matches a stored "m:<id>" key. Keeping the two cases as separate
	// anti-joins lets SQLite use idx_messages_mailbox_thread for the normal
	// stored-key case and the primary key for the legacy empty-key case.
	existsStoredWhere := append(append([]string(nil), existsBaseWhere...),
		`n.thread_key = `+threadKeyExpr("m"))
	existsLegacyWhere := append(append([]string(nil), existsBaseWhere...),
		`n.thread_key = ''`,
		`m.thread_key LIKE 'm:%'`,
		`n.id = substr(m.thread_key, 3)`,
	)
	where := append([]string(nil), matchWhere...)
	args := append([]any(nil), matchArgs...)
	where = append(where, `NOT EXISTS (SELECT 1 FROM messages n WHERE `+strings.Join(existsStoredWhere, ` AND `)+`)`)
	args = append(args, existsBaseArgs...)
	where = append(where, `NOT EXISTS (SELECT 1 FROM messages n WHERE `+strings.Join(existsLegacyWhere, ` AND `)+`)`)
	args = append(args, existsBaseArgs...)
	where, args = appendMessageCursor(where, args, q)
	if searchFTSQuery == "" && q.Search != "" && r.s.postgresSearchReady() && postgresSearchQueryable(q.Search) &&
		r.postgresSearchCandidate(ctx, q.Search, baseWhere, baseArgs,
			messageSearchCandidateBudget(q, true)) {
		where = append(where, `(`+messageSearchPostgresExpr("m")+` LIKE ?)`)
		args = append(args, postgresLikeContains(q.Search))
	}
	query := `SELECT m.id, m.mailbox_id, ` + threadKeyExpr("m") + ` AS thread_key, m.received_ms`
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
	// The raw thread_key equality lets the planner use the thread index while
	// the empty-key fallback preserves the effective thread key for rows that
	// predate the threading migration.
	memberWhere := append([]string(nil), baseWhere...)
	memberArgs := append([]any(nil), baseArgs...)
	var pairClauses []string
	for _, item := range latest {
		if strings.HasPrefix(item.threadKey, "m:") {
			pairClauses = append(pairClauses, `(m.mailbox_id = ? AND (m.thread_key = ? OR (m.thread_key = '' AND m.id = ?)))`)
			memberArgs = append(memberArgs, item.mailboxID, item.threadKey, strings.TrimPrefix(item.threadKey, "m:"))
			continue
		}
		pairClauses = append(pairClauses, `(m.mailbox_id = ? AND m.thread_key = ?)`)
		memberArgs = append(memberArgs, item.mailboxID, item.threadKey)
	}
	memberWhere = append(memberWhere, `(`+strings.Join(pairClauses, ` OR `)+`)`)
	memberQuery := `SELECT ` + messageCols + ` FROM messages m WHERE ` + strings.Join(memberWhere, ` AND `) +
		` ORDER BY m.mailbox_id ASC, ` + threadKeyExpr("m") + ` ASC, m.received_ms ASC, m.id ASC`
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
		key := m.MailboxID + "\x00" + effectiveThreadKey(m.ThreadKey, m.ID)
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

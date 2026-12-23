package store

import (
	"context"
	"strings"
	"unicode/utf8"
)

const (
	messageSearchFTSTable       = "message_search_fts"
	messageSearchFTSInsert      = "messages_search_fts_ai"
	messageSearchFTSDelete      = "messages_search_fts_ad"
	messageSearchFTSUpdate      = "messages_search_fts_au"
	messageSearchSavepoint      = "mail_message_search_index"
	messageSearchCandidateLimit = 1024
)

// messageSearchFields are the raw message columns covered by the optional
// SQLite candidate index. ListMessages searches all of them; ListThreads
// searches a subset. Indexing the union is safe because every caller still
// applies its original LIKE predicates to the candidate rows, so rows matched
// only through a field outside a caller's subset are discarded afterward.
var messageSearchFields = []string{
	"subject",
	"from_name",
	"from_address",
	"to_json",
	"cc_json",
	"reply_to",
	"list_id",
	"rfc_message_id",
	"snippet",
}

// ensureMessageSearchIndex creates the optional SQLite FTS5 trigram index
// and its maintenance triggers when needed. It reports whether the candidate
// index can be used. Any index failure disables the optimization for this
// store instead of affecting query results or writes.
func (s *Store) ensureMessageSearchIndex(ctx context.Context) bool {
	if s.dialect != dialectSQLite {
		return false
	}
	if s.searchIndexDisabled != nil && s.searchIndexDisabled.Load() {
		return false
	}
	var ok bool
	var err error
	if s.tx != nil {
		ok, err = s.prepareMessageSearchIndexInSavepoint(ctx)
	} else {
		err = s.withTx(ctx, func(ts *Store) error {
			var err error
			ok, err = ts.prepareMessageSearchIndex(ctx)
			return err
		})
	}
	if err != nil {
		if ctx.Err() == nil && s.searchIndexDisabled != nil {
			s.searchIndexDisabled.Store(true)
		}
		return false
	}
	return ok
}

func (s *Store) prepareMessageSearchIndexInSavepoint(ctx context.Context) (bool, error) {
	if _, err := s.exec(ctx, `SAVEPOINT `+messageSearchSavepoint); err != nil {
		return false, err
	}
	ok, err := s.prepareMessageSearchIndex(ctx)
	if err != nil {
		_, _ = s.exec(ctx, `ROLLBACK TO SAVEPOINT `+messageSearchSavepoint)
		_, _ = s.exec(ctx, `RELEASE SAVEPOINT `+messageSearchSavepoint)
		return false, err
	}
	if _, err := s.exec(ctx, `RELEASE SAVEPOINT `+messageSearchSavepoint); err != nil {
		return false, err
	}
	return ok, nil
}

func (s *Store) prepareMessageSearchIndex(ctx context.Context) (bool, error) {
	var tableCount, triggerCount int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = ?`, messageSearchFTSTable).Scan(&tableCount); err != nil {
		return false, err
	}
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'trigger' AND name IN (?, ?, ?)`,
		messageSearchFTSInsert, messageSearchFTSDelete, messageSearchFTSUpdate).Scan(&triggerCount); err != nil {
		return false, err
	}
	if tableCount == 1 && triggerCount == 3 {
		return true, nil
	}
	columns := strings.Join(messageSearchFields, ", ")
	newColumns := make([]string, len(messageSearchFields))
	oldColumns := make([]string, len(messageSearchFields))
	for i, field := range messageSearchFields {
		newColumns[i] = "new." + field
		oldColumns[i] = "old." + field
	}
	newValues := strings.Join(newColumns, ", ")
	oldValues := strings.Join(oldColumns, ", ")
	statements := []string{
		`CREATE VIRTUAL TABLE IF NOT EXISTS ` + messageSearchFTSTable + ` USING fts5(
			` + columns + `,
			content='messages',
			content_rowid='rowid',
			tokenize='trigram'
		)`,
		`CREATE TRIGGER IF NOT EXISTS ` + messageSearchFTSInsert + ` AFTER INSERT ON messages BEGIN
			INSERT INTO ` + messageSearchFTSTable + `(rowid, ` + columns + `)
			VALUES (new.rowid, ` + newValues + `);
		END`,
		`CREATE TRIGGER IF NOT EXISTS ` + messageSearchFTSDelete + ` AFTER DELETE ON messages BEGIN
			INSERT INTO ` + messageSearchFTSTable + `(` + messageSearchFTSTable + `, rowid, ` + columns + `)
			VALUES ('delete', old.rowid, ` + oldValues + `);
		END`,
		`CREATE TRIGGER IF NOT EXISTS ` + messageSearchFTSUpdate + ` AFTER UPDATE OF ` + columns + ` ON messages BEGIN
			INSERT INTO ` + messageSearchFTSTable + `(` + messageSearchFTSTable + `, rowid, ` + columns + `)
			VALUES ('delete', old.rowid, ` + oldValues + `);
			INSERT INTO ` + messageSearchFTSTable + `(rowid, ` + columns + `)
			VALUES (new.rowid, ` + newValues + `);
		END`,
	}
	for _, stmt := range statements {
		if _, err := s.exec(ctx, stmt); err != nil {
			return false, err
		}
	}
	// Rebuild covers rows that predate the index and any partial index state.
	if _, err := s.exec(ctx, `INSERT INTO `+messageSearchFTSTable+`(`+messageSearchFTSTable+`) VALUES ('rebuild')`); err != nil {
		return false, err
	}
	return true, nil
}

// messageSearchCandidate returns a SQLite FTS5 MATCH query when the candidate
// set is small enough to drive the scan. The trigram phrase is only a superset
// filter; callers keep their original LOWER(...) LIKE predicates for exact
// semantics. Large candidate sets fall back to the received-order LIKE scan
// so common terms still stop after filling one page.
func (r *messageRepo) messageSearchCandidate(ctx context.Context, search string, baseWhere []string, baseArgs []any) (string, bool) {
	if r.s.dialect != dialectSQLite || search == "" {
		return "", false
	}
	needle := strings.ToLower(search)
	if !messageSearchFTSQueryable(needle) {
		return "", false
	}
	if !r.s.ensureMessageSearchIndex(ctx) {
		return "", false
	}
	ftsQuery := `"` + strings.ReplaceAll(needle, `"`, `""`) + `"`
	probe := `SELECT 1 FROM (SELECT rowid FROM ` + messageSearchFTSTable +
		` WHERE ` + messageSearchFTSTable + ` MATCH ?) f
		CROSS JOIN messages m ON m.rowid = f.rowid`
	if len(baseWhere) > 0 {
		probe += ` WHERE ` + strings.Join(baseWhere, ` AND `)
	}
	probe += ` LIMIT ?`
	probeArgs := make([]any, 0, len(baseArgs)+2)
	probeArgs = append(probeArgs, ftsQuery)
	probeArgs = append(probeArgs, baseArgs...)
	probeArgs = append(probeArgs, messageSearchCandidateLimit+1)
	rows, err := r.s.query(ctx, probe, probeArgs...)
	if err != nil {
		if ctx.Err() == nil && r.s.searchIndexDisabled != nil {
			r.s.searchIndexDisabled.Store(true)
		}
		return "", false
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > messageSearchCandidateLimit {
			return "", false
		}
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() == nil && r.s.searchIndexDisabled != nil {
			r.s.searchIndexDisabled.Store(true)
		}
		return "", false
	}
	return ftsQuery, true
}

func messageSearchFTSQueryable(needle string) bool {
	if !utf8.ValidString(needle) || utf8.RuneCountInString(needle) < 3 {
		return false
	}
	for _, r := range needle {
		// Trigram MATCH needs at least one trigram and quoted FTS syntax is
		// safest for ordinary text; unusual inputs fall back to plain LIKE.
		if r == 0 || r == '"' || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

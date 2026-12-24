package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"mail/internal/domain"
)

func (s *Store) Meta() domain.MetaRepo                { return &metaRepo{s} }
func (s *Store) Mailboxes() domain.MailboxRepo        { return &mailboxRepo{s} }
func (s *Store) Folders() domain.FolderRepo           { return &folderRepo{s} }
func (s *Store) Messages() domain.MessageRepo         { return &messageRepo{s} }
func (s *Store) SyncStates() domain.SyncStateRepo     { return &syncStateRepo{s} }
func (s *Store) Arrivals() domain.ArrivalRepo         { return &arrivalRepo{s} }
func (s *Store) Settings() domain.SettingRepo         { return &settingRepo{s} }
func (s *Store) Drafts() domain.DraftRepo             { return &draftRepo{s} }
func (s *Store) Uploads() domain.UploadRepo           { return &uploadRepo{s} }
func (s *Store) Attempts() domain.AttemptRepo         { return &attemptRepo{s} }
func (s *Store) Destinations() domain.DestinationRepo { return &destinationRepo{s} }
func (s *Store) Rules() domain.RuleRepo               { return &ruleRepo{s} }
func (s *Store) Jobs() domain.JobRepo                 { return &jobRepo{s} }
func (s *Store) Links() domain.LinkRepo               { return &linkRepo{s} }
func (s *Store) Sessions() domain.SessionRepo         { return &sessionRepo{s} }
func (s *Store) OAuthStates() domain.OAuthStateRepo   { return &oauthStateRepo{s} }
func (s *Store) Unsubscribes() domain.UnsubscribeRepo { return &unsubscribeRepo{s} }
func (s *Store) Receipts() domain.ReceiptRepo         { return &receiptRepo{s} }
func (s *Store) Stats() domain.StatsRepo              { return &statsRepo{s} }
func (s *Store) MCPTokens() domain.MCPTokenRepo       { return &mcpTokenRepo{s} }
func (s *Store) AISummaries() domain.AISummaryRepo    { return &aiSummaryRepo{s} }
func (s *Store) AIConfig() domain.AIConfigRepo        { return &aiConfigRepo{s} }

type metaRepo struct{ s *Store }

func (r *metaRepo) Get(ctx context.Context, key string) (string, error) {
	var value string
	if err := r.s.queryRow(ctx, `SELECT value FROM meta WHERE "key" = ?`, key).Scan(&value); err != nil {
		return "", mapNotFound(err)
	}
	return value, nil
}

func (r *metaRepo) Set(ctx context.Context, key, value string) error {
	_, err := r.s.exec(ctx, `INSERT INTO meta ("key", value) VALUES (?, ?)
		ON CONFLICT("key") DO UPDATE SET value = excluded.value`, key, value)
	return mapWriteError("set meta", err)
}

func (r *metaRepo) Delete(ctx context.Context, key string) error {
	_, err := r.s.exec(ctx, `DELETE FROM meta WHERE "key" = ?`, key)
	return err
}

type mailboxRepo struct{ s *Store }

const mailboxCols = `id, name, provider, email, provider_account_id, display_name,
	sort_order, config_json, state, status_message, last_error, created_at, updated_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMailbox(row rowScanner) (*domain.Mailbox, error) {
	var m domain.Mailbox
	var provider, state, configJSON string
	var sortOrder, createdAt, updatedAt int64
	err := row.Scan(
		&m.ID, &m.Name, &provider, &m.Email, &m.ProviderAccountID, &m.DisplayName,
		&sortOrder, &configJSON, &state, &m.StatusMessage, &m.LastError, &createdAt, &updatedAt,
	)
	if err != nil {
		return nil, mapNotFound(err)
	}
	m.Provider = domain.ProviderKind(provider)
	m.State = domain.MailboxState(state)
	m.SortOrder = int(sortOrder)
	m.CreatedAt = fromMS(createdAt)
	m.UpdatedAt = fromMS(updatedAt)
	if configJSON != "" {
		if err := json.Unmarshal([]byte(configJSON), &m.Config); err != nil {
			return nil, fmt.Errorf("%w: stored mailbox config is corrupt", domain.ErrInvalid)
		}
	}
	return &m, nil
}

func (r *mailboxRepo) CreateMailbox(ctx context.Context, m *domain.Mailbox) error {
	cfg, err := json.Marshal(m.Config)
	if err != nil {
		return fmt.Errorf("%w: encode mailbox config", domain.ErrInvalid)
	}
	_, err = r.s.exec(ctx, `INSERT INTO mailboxes (
		id, name, provider, email, provider_account_id, display_name, sort_order,
		config_json, state, status_message, last_error, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Name, string(m.Provider), m.Email, m.ProviderAccountID, m.DisplayName, m.SortOrder,
		string(cfg), string(m.State), m.StatusMessage, m.LastError, ms(m.CreatedAt), ms(m.UpdatedAt))
	return mapWriteError("create mailbox", err)
}

func (r *mailboxRepo) UpdateMailbox(ctx context.Context, m *domain.Mailbox) error {
	cfg, err := json.Marshal(m.Config)
	if err != nil {
		return fmt.Errorf("%w: encode mailbox config", domain.ErrInvalid)
	}
	res, err := r.s.exec(ctx, `UPDATE mailboxes SET
		name = ?, provider = ?, email = ?, provider_account_id = ?, display_name = ?,
		sort_order = ?, config_json = ?, state = ?, status_message = ?, last_error = ?,
		updated_at = ?
		WHERE id = ?`,
		m.Name, string(m.Provider), m.Email, m.ProviderAccountID, m.DisplayName,
		m.SortOrder, string(cfg), string(m.State), m.StatusMessage, m.LastError,
		ms(m.UpdatedAt), m.ID)
	if err != nil {
		return mapWriteError("update mailbox", err)
	}
	return requireAffected(res, "update mailbox")
}

func (r *mailboxRepo) GetMailbox(ctx context.Context, id string) (*domain.Mailbox, error) {
	return scanMailbox(r.s.queryRow(ctx, `SELECT `+mailboxCols+` FROM mailboxes WHERE id = ?`, id))
}

func (r *mailboxRepo) ListMailboxes(ctx context.Context) ([]domain.Mailbox, error) {
	rows, err := r.s.query(ctx, `SELECT `+mailboxCols+` FROM mailboxes
		ORDER BY sort_order ASC, created_at ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Mailbox, 0)
	for rows.Next() {
		m, err := scanMailbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *mailboxRepo) DeleteMailbox(ctx context.Context, id string) error {
	if _, err := r.s.exec(ctx, `DELETE FROM ai_summaries WHERE mailbox_id = ?`, id); err != nil {
		return err
	}
	_, err := r.s.exec(ctx, `DELETE FROM mailboxes WHERE id = ?`, id)
	return err
}

func (r *mailboxRepo) GetCredential(ctx context.Context, mailboxID string) (*domain.MailboxCredential, error) {
	var c domain.MailboxCredential
	var updatedAt int64
	err := r.s.queryRow(ctx, `SELECT mailbox_id, kind, ciphertext, updated_at
		FROM mailbox_credentials WHERE mailbox_id = ?`, mailboxID).
		Scan(&c.MailboxID, &c.Kind, &c.Ciphertext, &updatedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	c.UpdatedAt = fromMS(updatedAt)
	return &c, nil
}

func (r *mailboxRepo) PutCredential(ctx context.Context, c *domain.MailboxCredential) error {
	_, err := r.s.exec(ctx, `INSERT INTO mailbox_credentials (mailbox_id, kind, ciphertext, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(mailbox_id) DO UPDATE SET
			kind = excluded.kind,
			ciphertext = excluded.ciphertext,
			updated_at = excluded.updated_at`,
		c.MailboxID, c.Kind, c.Ciphertext, ms(c.UpdatedAt))
	return mapWriteError("put credential", err)
}

func (r *mailboxRepo) DeleteCredential(ctx context.Context, mailboxID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM mailbox_credentials WHERE mailbox_id = ?`, mailboxID)
	return err
}

type folderRepo struct{ s *Store }

const folderCols = `id, mailbox_id, provider_id, name, parent_id, role, unread_count,
	total_count, counts_known, sort_order, updated_at`

func scanFolder(row rowScanner) (*domain.Folder, error) {
	var f domain.Folder
	var role string
	var unread, total, countsKnown, sortOrder, updatedAt int64
	err := row.Scan(&f.ID, &f.MailboxID, &f.ProviderID, &f.Name, &f.ParentID, &role,
		&unread, &total, &countsKnown, &sortOrder, &updatedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	f.Role = domain.FolderRole(role)
	f.UnreadCount = int(unread)
	f.TotalCount = int(total)
	f.CountsKnown = intBool(countsKnown)
	f.SortOrder = int(sortOrder)
	f.UpdatedAt = fromMS(updatedAt)
	return &f, nil
}

func (r *folderRepo) ReplaceFolders(ctx context.Context, mailboxID string, folders []domain.Folder) error {
	return r.s.withTx(ctx, func(ts *Store) error {
		providerIDs := make([]string, 0, len(folders))
		seen := make(map[string]struct{}, len(folders))
		for _, f := range folders {
			if _, ok := seen[f.ProviderID]; ok {
				continue
			}
			seen[f.ProviderID] = struct{}{}
			providerIDs = append(providerIDs, f.ProviderID)
		}
		for _, f := range folders {
			_, err := ts.exec(ctx, `INSERT INTO folders (
				id, mailbox_id, provider_id, name, parent_id, role, unread_count,
				total_count, counts_known, sort_order, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(mailbox_id, provider_id) DO UPDATE SET
				name = excluded.name,
				parent_id = excluded.parent_id,
				role = excluded.role,
				unread_count = excluded.unread_count,
				total_count = excluded.total_count,
				counts_known = excluded.counts_known,
				sort_order = excluded.sort_order,
				updated_at = excluded.updated_at`,
				f.ID, mailboxID, f.ProviderID, f.Name, f.ParentID, string(f.Role),
				f.UnreadCount, f.TotalCount, boolInt(f.CountsKnown), f.SortOrder, ms(f.UpdatedAt))
			if err != nil {
				return mapWriteError("replace folders", err)
			}
		}
		if len(providerIDs) == 0 {
			_, err := ts.exec(ctx, `DELETE FROM folders WHERE mailbox_id = ?`, mailboxID)
			return err
		}
		args := append([]any{mailboxID}, stringArgs(providerIDs)...)
		_, err := ts.exec(ctx, `DELETE FROM folders
			WHERE mailbox_id = ? AND provider_id NOT IN (`+placeholders(len(providerIDs))+`)`, args...)
		return err
	})
}

func (r *folderRepo) ListFolders(ctx context.Context, mailboxID string) ([]domain.Folder, error) {
	rows, err := r.s.query(ctx, `SELECT `+folderCols+` FROM folders
		WHERE mailbox_id = ? ORDER BY sort_order ASC, provider_id ASC, id ASC`, mailboxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Folder, 0)
	for rows.Next() {
		f, err := scanFolder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *folderRepo) GetFolder(ctx context.Context, mailboxID, providerID string) (*domain.Folder, error) {
	return scanFolder(r.s.queryRow(ctx, `SELECT `+folderCols+` FROM folders
		WHERE mailbox_id = ? AND provider_id = ?`, mailboxID, providerID))
}

func (r *folderRepo) UpdateFolderCounts(ctx context.Context, mailboxID, providerID string, total, unread int, countsKnown bool, updatedAt time.Time) error {
	_, err := r.s.exec(ctx, `UPDATE folders
		SET total_count = ?, unread_count = ?, counts_known = ?, updated_at = ?
		WHERE mailbox_id = ? AND provider_id = ?`,
		total, unread, boolInt(countsKnown), ms(updatedAt), mailboxID, providerID)
	return err
}

func (r *folderRepo) AdjustFolderUnread(ctx context.Context, mailboxID, providerID string, delta int, updatedAt time.Time) error {
	return r.AdjustFolderCounts(ctx, mailboxID, providerID, delta, 0, updatedAt)
}

func (r *folderRepo) AdjustFolderCounts(ctx context.Context, mailboxID, providerID string, unreadDelta, totalDelta int, updatedAt time.Time) error {
	if unreadDelta == 0 && totalDelta == 0 {
		return nil
	}
	_, err := r.s.exec(ctx, `UPDATE folders
		SET unread_count = MAX(unread_count + ?, 0),
			total_count = MAX(total_count + ?, 0),
			updated_at = ?
		WHERE mailbox_id = ? AND provider_id = ? AND counts_known = 1`,
		unreadDelta, totalDelta, ms(updatedAt), mailboxID, providerID)
	return err
}

func (r *folderRepo) DeleteFolders(ctx context.Context, mailboxID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM folders WHERE mailbox_id = ?`, mailboxID)
	return err
}

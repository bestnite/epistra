package store

import (
	"context"
	"fmt"
	"time"

	"mail/internal/domain"
)

type settingRepo struct{ s *Store }

func (r *settingRepo) Get(ctx context.Context, scope, ownerID, key string) (*domain.Setting, error) {
	var out domain.Setting
	var updatedAt int64
	err := r.s.queryRow(ctx, `SELECT scope, owner_id, "key", value, updated_at
		FROM settings WHERE scope = ? AND owner_id = ? AND "key" = ?`,
		scope, ownerID, key).Scan(&out.Scope, &out.OwnerID, &out.Key, &out.Value, &updatedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	out.UpdatedAt = fromMS(updatedAt)
	return &out, nil
}

func (r *settingRepo) Put(ctx context.Context, v *domain.Setting) error {
	_, err := r.s.exec(ctx, `INSERT INTO settings (scope, owner_id, "key", value, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(scope, owner_id, "key") DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at`,
		v.Scope, v.OwnerID, v.Key, v.Value, ms(v.UpdatedAt))
	return mapWriteError("put setting", err)
}

func (r *settingRepo) Delete(ctx context.Context, scope, ownerID, key string) error {
	_, err := r.s.exec(ctx, `DELETE FROM settings
		WHERE scope = ? AND owner_id = ? AND "key" = ?`, scope, ownerID, key)
	return err
}

func (r *settingRepo) List(ctx context.Context, scope, ownerID string) ([]domain.Setting, error) {
	rows, err := r.s.query(ctx, `SELECT scope, owner_id, "key", value, updated_at
		FROM settings WHERE scope = ? AND owner_id = ? ORDER BY "key" ASC`, scope, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Setting, 0)
	for rows.Next() {
		var v domain.Setting
		var updatedAt int64
		if err := rows.Scan(&v.Scope, &v.OwnerID, &v.Key, &v.Value, &updatedAt); err != nil {
			return nil, err
		}
		v.UpdatedAt = fromMS(updatedAt)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *settingRepo) DeleteOwner(ctx context.Context, ownerID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM settings WHERE owner_id = ?`, ownerID)
	return err
}

type draftRepo struct{ s *Store }

const draftHeaderCols = `id, mailbox_id, version, mode, subject, to_json, cc_json, bcc_json,
	from_name, from_email, priority, request_receipt, reply_to, in_reply_to,
	"references", inline_upload_ids_json, attachment_ids_json, status, signature_auto,
	unsubscribe_draft, created_at, updated_at`

const draftCols = draftHeaderCols + `, body_html, body_text, quote_html, quote_text`
const draftSummaryCols = draftHeaderCols + `,
	COALESCE(NULLIF(trim(substr(body_text, 1, 400)), ''), substr(body_html, 1, 1200)) AS preview`

func scanDraft(row rowScanner) (*domain.Draft, error) {
	return scanDraftRow(row, false)
}

func scanDraftRow(row rowScanner, summary bool) (*domain.Draft, error) {
	var d domain.Draft
	var version, sigAuto, unsubDraft, requestReceipt, createdAt, updatedAt int64
	var toJSON, ccJSON, bccJSON, inlineJSON, attachJSON string
	fields := []any{&d.ID, &d.MailboxID, &version, &d.Mode, &d.Subject,
		&toJSON, &ccJSON, &bccJSON, &d.FromName, &d.FromEmail, &d.Priority,
		&requestReceipt, &d.ReplyTo, &d.InReplyTo, &d.References, &inlineJSON,
		&attachJSON, &d.Status, &sigAuto, &unsubDraft, &createdAt, &updatedAt}
	if summary {
		fields = append(fields, &d.Preview)
	} else {
		fields = append(fields, &d.BodyHTML, &d.BodyText, &d.QuoteHTML, &d.QuoteText)
	}
	err := row.Scan(fields...)
	if err != nil {
		return nil, mapNotFound(err)
	}
	d.Version = version
	d.SignatureAuto = intBool(sigAuto)
	d.UnsubscribeDraft = intBool(unsubDraft)
	d.RequestReceipt = intBool(requestReceipt)
	d.CreatedAt = fromMS(createdAt)
	d.UpdatedAt = fromMS(updatedAt)
	if d.To, err = parseSlice[domain.Address](toJSON); err != nil {
		return nil, err
	}
	if d.Cc, err = parseSlice[domain.Address](ccJSON); err != nil {
		return nil, err
	}
	if d.Bcc, err = parseSlice[domain.Address](bccJSON); err != nil {
		return nil, err
	}
	if d.InlineUploadIDs, err = parseSlice[string](inlineJSON); err != nil {
		return nil, err
	}
	if d.AttachmentIDs, err = parseSlice[string](attachJSON); err != nil {
		return nil, err
	}
	return &d, nil
}

func (r *draftRepo) CreateDraft(ctx context.Context, d *domain.Draft) error {
	if d == nil {
		return errInvalid("nil draft")
	}
	toJSON, err := jsonSlice(d.To)
	if err != nil {
		return err
	}
	ccJSON, err := jsonSlice(d.Cc)
	if err != nil {
		return err
	}
	bccJSON, err := jsonSlice(d.Bcc)
	if err != nil {
		return err
	}
	inlineJSON, err := jsonSlice(d.InlineUploadIDs)
	if err != nil {
		return err
	}
	attachJSON, err := jsonSlice(d.AttachmentIDs)
	if err != nil {
		return err
	}
	_, err = r.s.exec(ctx, `INSERT INTO drafts (
		id, mailbox_id, version, mode, subject, to_json, cc_json, bcc_json,
		from_name, from_email, priority, request_receipt, reply_to, in_reply_to,
		"references", body_html, body_text, quote_html, quote_text,
		inline_upload_ids_json, attachment_ids_json, status, signature_auto,
		unsubscribe_draft, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.MailboxID, d.Version, d.Mode, d.Subject, toJSON, ccJSON, bccJSON,
		d.FromName, d.FromEmail, d.Priority, boolInt(d.RequestReceipt), d.ReplyTo,
		d.InReplyTo, d.References, d.BodyHTML, d.BodyText, d.QuoteHTML,
		d.QuoteText, inlineJSON, attachJSON, d.Status, boolInt(d.SignatureAuto),
		boolInt(d.UnsubscribeDraft), ms(d.CreatedAt), ms(d.UpdatedAt))
	return mapWriteError("create draft", err)
}

func (r *draftRepo) GetDraft(ctx context.Context, id string) (*domain.Draft, error) {
	return scanDraft(r.s.queryRow(ctx, `SELECT `+draftCols+` FROM drafts WHERE id = ?`, id))
}

func (r *draftRepo) ListDrafts(ctx context.Context, mailboxID string, limit, offset int) ([]domain.Draft, error) {
	query := `SELECT ` + draftCols + ` FROM drafts`
	var args []any
	if mailboxID != "" {
		query += ` WHERE mailbox_id = ?`
		args = append(args, mailboxID)
	}
	query += ` ORDER BY updated_at DESC, id DESC LIMIT ? OFFSET ?`
	if offset < 0 {
		offset = 0
	}
	args = append(args, positiveLimit(limit, 50), offset)
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Draft, 0)
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// listEditableDrafts runs one SQL query over editable rows only. An empty
// mailboxID keeps the compose list scope: only drafts belonging to existing
// mailboxes are returned. Rows are ordered newest updated first, then by id
// ascending to match compose.ListDrafts.
func (r *draftRepo) listEditableDrafts(ctx context.Context, mailboxID string, summary bool) ([]domain.Draft, error) {
	cols := draftCols
	if summary {
		cols = draftSummaryCols
	}
	query := `SELECT ` + cols + ` FROM drafts WHERE status = 'draft'`
	var args []any
	if mailboxID != "" {
		query += ` AND mailbox_id = ?`
		args = append(args, mailboxID)
	} else {
		query += ` AND mailbox_id IN (SELECT id FROM mailboxes)`
	}
	query += ` ORDER BY updated_at DESC, id ASC`
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Draft, 0)
	for rows.Next() {
		d, err := scanDraftRow(rows, summary)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListEditableDrafts returns full editable drafts ordered newest updated first.
// It filters draft status in SQL so sent and discarded rows are never loaded.
func (r *draftRepo) ListEditableDrafts(ctx context.Context, mailboxID string) ([]domain.Draft, error) {
	return r.listEditableDrafts(ctx, mailboxID, false)
}

// ListDraftSummaries returns editable drafts with header fields and a bounded
// preview. Full body and quote columns are not selected; Preview contains the
// bounded text or HTML prefix for the compose layer to normalize.
func (r *draftRepo) ListDraftSummaries(ctx context.Context, mailboxID string) ([]domain.Draft, error) {
	return r.listEditableDrafts(ctx, mailboxID, true)
}

func (r *draftRepo) UpdateDraft(ctx context.Context, d *domain.Draft, expectedVersion int64) error {
	if d == nil {
		return errInvalid("nil draft")
	}
	toJSON, err := jsonSlice(d.To)
	if err != nil {
		return err
	}
	ccJSON, err := jsonSlice(d.Cc)
	if err != nil {
		return err
	}
	bccJSON, err := jsonSlice(d.Bcc)
	if err != nil {
		return err
	}
	inlineJSON, err := jsonSlice(d.InlineUploadIDs)
	if err != nil {
		return err
	}
	attachJSON, err := jsonSlice(d.AttachmentIDs)
	if err != nil {
		return err
	}
	res, err := r.s.exec(ctx, `UPDATE drafts SET
		mailbox_id = ?,
		version = ?, mode = ?, subject = ?, to_json = ?, cc_json = ?, bcc_json = ?,
		from_name = ?, from_email = ?, priority = ?, request_receipt = ?,
		reply_to = ?, in_reply_to = ?, "references" = ?, body_html = ?, body_text = ?,
		quote_html = ?, quote_text = ?, inline_upload_ids_json = ?,
		attachment_ids_json = ?, status = ?, signature_auto = ?,
		unsubscribe_draft = ?, updated_at = ?
		WHERE id = ? AND version = ?`,
		d.MailboxID, d.Version, d.Mode, d.Subject, toJSON, ccJSON, bccJSON,
		d.FromName, d.FromEmail, d.Priority, boolInt(d.RequestReceipt), d.ReplyTo,
		d.InReplyTo, d.References, d.BodyHTML, d.BodyText, d.QuoteHTML,
		d.QuoteText, inlineJSON, attachJSON, d.Status, boolInt(d.SignatureAuto),
		boolInt(d.UnsubscribeDraft), ms(d.UpdatedAt), d.ID, expectedVersion)
	if err != nil {
		return mapWriteError("update draft", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	var current int64
	err = r.s.queryRow(ctx, `SELECT version FROM drafts WHERE id = ?`, d.ID).Scan(&current)
	if err != nil {
		return mapNotFound(err)
	}
	if current != expectedVersion {
		return fmt.Errorf("%w: draft version mismatch", domain.ErrConflict)
	}
	return fmt.Errorf("%w: draft update did not apply", domain.ErrConflict)
}

func (r *draftRepo) DeleteDraft(ctx context.Context, id string) error {
	_, err := r.s.exec(ctx, `DELETE FROM drafts WHERE id = ?`, id)
	return err
}

func (r *draftRepo) CountDraftsByMailbox(ctx context.Context, mailboxID string) (int, error) {
	var count int64
	if err := r.s.queryRow(ctx, `SELECT COUNT(*) FROM drafts WHERE mailbox_id = ?`, mailboxID).Scan(&count); err != nil {
		return 0, err
	}
	return int(count), nil
}

func (r *draftRepo) CountEditableDrafts(ctx context.Context, mailboxID string) (int, error) {
	query := `SELECT COUNT(*) FROM drafts WHERE status = 'draft'`
	var args []any
	if mailboxID != "" {
		query += ` AND mailbox_id = ?`
		args = append(args, mailboxID)
	}
	var count int64
	if err := r.s.queryRow(ctx, query, args...).Scan(&count); err != nil {
		return 0, err
	}
	return int(count), nil
}

type uploadRepo struct{ s *Store }

const uploadCols = `id, mailbox_id, draft_id, filename, content_type, size, inline,
	sha256, storage_key, created_at, updated_at`

func scanUpload(row rowScanner) (*domain.Upload, error) {
	var u domain.Upload
	var inline, createdAt, updatedAt int64
	err := row.Scan(&u.ID, &u.MailboxID, &u.DraftID, &u.Filename, &u.ContentType,
		&u.Size, &inline, &u.SHA256, &u.StorageKey, &createdAt, &updatedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	u.Inline = intBool(inline)
	u.CreatedAt = fromMS(createdAt)
	u.UpdatedAt = fromMS(updatedAt)
	return &u, nil
}

func (r *uploadRepo) CreateUpload(ctx context.Context, u *domain.Upload) error {
	if u == nil {
		return errInvalid("nil upload")
	}
	_, err := r.s.exec(ctx, `INSERT INTO uploads (
		id, mailbox_id, draft_id, filename, content_type, size, inline,
		sha256, storage_key, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.MailboxID, u.DraftID, u.Filename, u.ContentType, u.Size,
		boolInt(u.Inline), u.SHA256, u.StorageKey, ms(u.CreatedAt), ms(u.UpdatedAt))
	return mapWriteError("create upload", err)
}

func (r *uploadRepo) GetUpload(ctx context.Context, id string) (*domain.Upload, error) {
	return scanUpload(r.s.queryRow(ctx, `SELECT `+uploadCols+` FROM uploads WHERE id = ?`, id))
}

func (r *uploadRepo) ListUploads(ctx context.Context, draftID string) ([]domain.Upload, error) {
	rows, err := r.s.query(ctx, `SELECT `+uploadCols+` FROM uploads
		WHERE draft_id = ? ORDER BY created_at ASC, id ASC`, draftID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Upload, 0)
	for rows.Next() {
		u, err := scanUpload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *uploadRepo) UpdateUpload(ctx context.Context, u *domain.Upload) error {
	if u == nil {
		return errInvalid("nil upload")
	}
	res, err := r.s.exec(ctx, `UPDATE uploads SET
		mailbox_id = ?, draft_id = ?, filename = ?, content_type = ?, size = ?,
		inline = ?, sha256 = ?, storage_key = ?, updated_at = ?
		WHERE id = ?`,
		u.MailboxID, u.DraftID, u.Filename, u.ContentType, u.Size,
		boolInt(u.Inline), u.SHA256, u.StorageKey, ms(u.UpdatedAt), u.ID)
	if err != nil {
		return mapWriteError("update upload", err)
	}
	return requireAffected(res, "update upload")
}

func (r *uploadRepo) DeleteUpload(ctx context.Context, id string) error {
	_, err := r.s.exec(ctx, `DELETE FROM uploads WHERE id = ?`, id)
	return err
}

func (r *uploadRepo) ListAllUploads(ctx context.Context) ([]domain.Upload, error) {
	rows, err := r.s.query(ctx, `SELECT `+uploadCols+` FROM uploads ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Upload, 0)
	for rows.Next() {
		u, err := scanUpload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *uploadRepo) SetUploadDraft(ctx context.Context, id, draftID string) error {
	res, err := r.s.exec(ctx, `UPDATE uploads SET draft_id = ?, updated_at = ? WHERE id = ?`,
		draftID, ms(time.Now()), id)
	if err != nil {
		return err
	}
	return requireAffected(res, "set upload draft")
}

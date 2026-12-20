package store

import (
	"context"
	"time"

	"mail/internal/domain"
)

type sessionRepo struct{ s *Store }

const sessionCols = `id, token_hash, csrf, kind, user_agent, created_at,
	last_seen_at, expires_at, fresh_until, revoked_at`

func scanSession(row rowScanner) (*domain.Session, error) {
	var s domain.Session
	var createdAt, lastSeenAt, expiresAt, freshUntil, revokedAt int64
	err := row.Scan(&s.ID, &s.TokenHash, &s.CSRF, &s.Kind, &s.UserAgent,
		&createdAt, &lastSeenAt, &expiresAt, &freshUntil, &revokedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	s.CreatedAt = fromMS(createdAt)
	s.LastSeenAt = fromMS(lastSeenAt)
	s.ExpiresAt = fromMS(expiresAt)
	s.FreshUntil = fromMS(freshUntil)
	s.RevokedAt = fromMS(revokedAt)
	return &s, nil
}

func (r *sessionRepo) CreateSession(ctx context.Context, s *domain.Session) error {
	if s == nil {
		return errInvalid("nil session")
	}
	_, err := r.s.exec(ctx, `INSERT INTO sessions (
		id, token_hash, csrf, kind, user_agent, created_at, last_seen_at,
		expires_at, fresh_until, revoked_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.ID, s.TokenHash, s.CSRF, s.Kind, s.UserAgent, ms(s.CreatedAt),
		ms(s.LastSeenAt), ms(s.ExpiresAt), ms(s.FreshUntil), ms(s.RevokedAt))
	return mapWriteError("create session", err)
}

func (r *sessionRepo) GetSession(ctx context.Context, id string) (*domain.Session, error) {
	return scanSession(r.s.queryRow(ctx, `SELECT `+sessionCols+`
		FROM sessions WHERE id = ?`, id))
}

func (r *sessionRepo) GetSessionByTokenHash(ctx context.Context, hash string) (*domain.Session, error) {
	return scanSession(r.s.queryRow(ctx, `SELECT `+sessionCols+`
		FROM sessions WHERE token_hash = ?`, hash))
}

func (r *sessionRepo) UpdateSession(ctx context.Context, s *domain.Session) error {
	if s == nil {
		return errInvalid("nil session")
	}
	res, err := r.s.exec(ctx, `UPDATE sessions SET
		token_hash = ?, csrf = ?, kind = ?, user_agent = ?, last_seen_at = ?,
		expires_at = ?, fresh_until = ?, revoked_at = ?
		WHERE id = ?`,
		s.TokenHash, s.CSRF, s.Kind, s.UserAgent, ms(s.LastSeenAt),
		ms(s.ExpiresAt), ms(s.FreshUntil), ms(s.RevokedAt), s.ID)
	if err != nil {
		return mapWriteError("update session", err)
	}
	return requireAffected(res, "update session")
}

func (r *sessionRepo) ListSessions(ctx context.Context) ([]domain.Session, error) {
	rows, err := r.s.query(ctx, `SELECT `+sessionCols+` FROM sessions
		ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Session, 0)
	for rows.Next() {
		s, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *sessionRepo) DeleteSession(ctx context.Context, id string) error {
	_, err := r.s.exec(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	return err
}

func (r *sessionRepo) DeleteSessionsByKind(ctx context.Context, kind string) error {
	_, err := r.s.exec(ctx, `DELETE FROM sessions WHERE kind = ?`, kind)
	return err
}

func (r *sessionRepo) DeleteExpiredSessions(ctx context.Context, before time.Time) (int64, error) {
	res, err := r.s.exec(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, ms(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

type oauthStateRepo struct{ s *Store }

const oauthStateCols = `state_hash, session_id, provider, mailbox_id,
	code_verifier_enc, redirect_uri, created_at, expires_at`

func scanOAuthState(row rowScanner) (*domain.OAuthState, error) {
	var st domain.OAuthState
	var createdAt, expiresAt int64
	err := row.Scan(&st.StateHash, &st.SessionID, &st.Provider, &st.MailboxID,
		&st.CodeVerifierEnc, &st.RedirectURI, &createdAt, &expiresAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	st.CreatedAt = fromMS(createdAt)
	st.ExpiresAt = fromMS(expiresAt)
	return &st, nil
}

func (r *oauthStateRepo) PutOAuthState(ctx context.Context, st *domain.OAuthState) error {
	if st == nil {
		return errInvalid("nil oauth state")
	}
	_, err := r.s.exec(ctx, `INSERT INTO oauth_states (
		state_hash, session_id, provider, mailbox_id, code_verifier_enc,
		redirect_uri, created_at, expires_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(state_hash) DO UPDATE SET
		session_id = excluded.session_id,
		provider = excluded.provider,
		mailbox_id = excluded.mailbox_id,
		code_verifier_enc = excluded.code_verifier_enc,
		redirect_uri = excluded.redirect_uri,
		created_at = excluded.created_at,
		expires_at = excluded.expires_at`,
		st.StateHash, st.SessionID, st.Provider, st.MailboxID,
		st.CodeVerifierEnc, st.RedirectURI, ms(st.CreatedAt), ms(st.ExpiresAt))
	return mapWriteError("put oauth state", err)
}

func (r *oauthStateRepo) ConsumeOAuthState(ctx context.Context, stateHash string) (*domain.OAuthState, error) {
	return scanOAuthState(r.s.queryRow(ctx, `DELETE FROM oauth_states
		WHERE state_hash = ? RETURNING `+oauthStateCols, stateHash))
}

func (r *oauthStateRepo) DeleteExpiredOAuthStates(ctx context.Context, before time.Time) (int64, error) {
	res, err := r.s.exec(ctx, `DELETE FROM oauth_states WHERE expires_at <= ?`, ms(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

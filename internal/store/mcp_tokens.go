package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"mail/internal/domain"
)

type mcpTokenRepo struct{ s *Store }

const mcpTokenCols = `id, name, token_prefix, token_hash, scopes_json, created_at, last_used_at`

func scanMCPToken(row rowScanner) (*domain.MCPToken, error) {
	var t domain.MCPToken
	var scopesJSON string
	var createdAt, lastUsedAt int64
	if err := row.Scan(&t.ID, &t.Name, &t.TokenPrefix, &t.TokenHash, &scopesJSON, &createdAt, &lastUsedAt); err != nil {
		return nil, mapNotFound(err)
	}
	if scopesJSON != "" {
		if err := json.Unmarshal([]byte(scopesJSON), &t.Scopes); err != nil {
			return nil, fmt.Errorf("%w: stored mcp token scopes are corrupt", domain.ErrInvalid)
		}
	}
	if t.Scopes == nil {
		t.Scopes = []string{}
	}
	t.CreatedAt = fromMS(createdAt)
	if lastUsedAt > 0 {
		at := fromMS(lastUsedAt)
		t.LastUsedAt = &at
	}
	return &t, nil
}

func (r *mcpTokenRepo) CreateToken(ctx context.Context, t *domain.MCPToken) error {
	if t == nil {
		return fmt.Errorf("%w: mcp token is required", domain.ErrInvalid)
	}
	scopes := t.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	raw, err := json.Marshal(scopes)
	if err != nil {
		return fmt.Errorf("%w: encode mcp token scopes", domain.ErrInvalid)
	}
	var lastUsed int64
	if t.LastUsedAt != nil && !t.LastUsedAt.IsZero() {
		lastUsed = ms(*t.LastUsedAt)
	}
	_, err = r.s.exec(ctx, `INSERT INTO mcp_tokens (
		id, name, token_prefix, token_hash, scopes_json, created_at, last_used_at
	) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Name, t.TokenPrefix, t.TokenHash, string(raw), ms(t.CreatedAt), lastUsed)
	return mapWriteError("create mcp token", err)
}

func (r *mcpTokenRepo) ListTokens(ctx context.Context) ([]domain.MCPToken, error) {
	rows, err := r.s.query(ctx, `SELECT `+mcpTokenCols+` FROM mcp_tokens
		ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.MCPToken, 0)
	for rows.Next() {
		t, err := scanMCPToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *mcpTokenRepo) GetTokenByHash(ctx context.Context, hash string) (*domain.MCPToken, error) {
	if hash == "" {
		return nil, domain.ErrNotFound
	}
	return scanMCPToken(r.s.queryRow(ctx, `SELECT `+mcpTokenCols+` FROM mcp_tokens
		WHERE token_hash = ?`, hash))
}

func (r *mcpTokenRepo) TouchToken(ctx context.Context, id string, at time.Time) error {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	res, err := r.s.exec(ctx, `UPDATE mcp_tokens SET last_used_at = ? WHERE id = ?`, ms(at), id)
	if err != nil {
		return mapWriteError("touch mcp token", err)
	}
	return requireAffected(res, "touch mcp token")
}

func (r *mcpTokenRepo) DeleteToken(ctx context.Context, id string) error {
	res, err := r.s.exec(ctx, `DELETE FROM mcp_tokens WHERE id = ?`, id)
	if err != nil {
		return mapWriteError("delete mcp token", err)
	}
	return requireAffected(res, "delete mcp token")
}

package store

import (
	"testing"
	"time"

	"mail/internal/domain"
)

func TestMCPTokenRepoLifecycle(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)

	created := testBase.Add(time.Minute)
	first := &domain.MCPToken{
		ID:          "mtok_first",
		Name:        "Reader",
		TokenPrefix: "mcp_abcdef",
		TokenHash:   "hash-first",
		Scopes:      []string{"read"},
		CreatedAt:   created,
	}
	second := &domain.MCPToken{
		ID:          "mtok_second",
		Name:        "Composer",
		TokenPrefix: "mcp_ghijkl",
		TokenHash:   "hash-second",
		Scopes:      []string{"read", "compose", "send"},
		CreatedAt:   created.Add(time.Second),
	}
	noErr(t, s.MCPTokens().CreateToken(ctx, first))
	noErr(t, s.MCPTokens().CreateToken(ctx, second))

	list, err := s.MCPTokens().ListTokens(ctx)
	noErr(t, err)
	if len(list) != 2 || list[0].ID != second.ID || list[1].ID != first.ID {
		t.Fatalf("token list = %+v", list)
	}
	if !strSlicesEqual(list[0].Scopes, []string{"read", "compose", "send"}) {
		t.Fatalf("token scopes = %v", list[0].Scopes)
	}
	if list[0].LastUsedAt != nil {
		t.Fatalf("new token lastUsedAt = %v, want nil", list[0].LastUsedAt)
	}

	got, err := s.MCPTokens().GetTokenByHash(ctx, "hash-second")
	noErr(t, err)
	if got == nil || got.ID != second.ID || got.TokenHash != "hash-second" {
		t.Fatalf("get token by hash = %+v", got)
	}
	_, err = s.MCPTokens().GetTokenByHash(ctx, "missing-hash")
	wantNotFound(t, err)

	usedAt := created.Add(10 * time.Second)
	noErr(t, s.MCPTokens().TouchToken(ctx, first.ID, usedAt))
	got, err = s.MCPTokens().GetTokenByHash(ctx, "hash-first")
	noErr(t, err)
	if got.LastUsedAt == nil || !got.LastUsedAt.Equal(usedAt) {
		t.Fatalf("touched lastUsedAt = %v, want %v", got.LastUsedAt, usedAt)
	}

	noErr(t, s.MCPTokens().DeleteToken(ctx, first.ID))
	_, err = s.MCPTokens().GetTokenByHash(ctx, "hash-first")
	wantNotFound(t, err)
	err = s.MCPTokens().DeleteToken(ctx, first.ID)
	wantNotFound(t, err)
	err = s.MCPTokens().CreateToken(ctx, &domain.MCPToken{
		ID: "mtok_dup", Name: "Dup", TokenPrefix: "mcp_dup", TokenHash: "hash-second", CreatedAt: usedAt,
	})
	wantUniqueConflict(t, err)
}

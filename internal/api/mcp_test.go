package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func mcpTestRPCRequest(t *testing.T, e *mailTestEnv, token string, id int, method string, params any) (int, http.Header, []byte) {
	t.Helper()
	payload := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal rpc: %v", err)
	}
	req, err := http.NewRequestWithContext(e.ctx, http.MethodPost, e.srv.URL+"/mcp", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new rpc request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("mcp %s: %v", method, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read mcp response: %v", err)
	}
	return resp.StatusCode, resp.Header, body
}

func mcpTestInitialize(t *testing.T, e *mailTestEnv, token string) {
	t.Helper()
	params := map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "mcp-api-test", "version": "1.0.0"},
	}
	status, _, body := mcpTestRPCRequest(t, e, token, 1, "initialize", params)
	mailTestWantStatus(t, "mcp initialize", status, http.StatusOK, body)
	if body[0] != '{' {
		t.Fatalf("initialize response is not JSON: %q", string(body))
	}
}

func mcpTestResult(t *testing.T, body []byte) map[string]any {
	t.Helper()
	doc := mailTestJSON(t, "mcp response", body)
	if rpcErr, ok := doc["error"]; ok {
		t.Fatalf("unexpected JSON-RPC error: %#v", rpcErr)
	}
	result, ok := doc["result"].(map[string]any)
	if !ok {
		t.Fatalf("MCP response missing result: %#v", doc)
	}
	return result
}

func mcpTestToolNames(t *testing.T, e *mailTestEnv, token string) []string {
	t.Helper()
	status, _, body := mcpTestRPCRequest(t, e, token, 2, "tools/list", map[string]any{})
	mailTestWantStatus(t, "mcp tools/list", status, http.StatusOK, body)
	result := mcpTestResult(t, body)
	rawTools, ok := result["tools"].([]any)
	if !ok {
		t.Fatalf("tools/list missing tools: %#v", result)
	}
	names := make([]string, 0, len(rawTools))
	for _, raw := range rawTools {
		tool, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("tool is not an object: %#v", raw)
		}
		name, _ := tool["name"].(string)
		if name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func mcpTestCallTool(t *testing.T, e *mailTestEnv, token, name string, args map[string]any) (map[string]any, bool, string) {
	t.Helper()
	status, _, body := mcpTestRPCRequest(t, e, token, 3, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	mailTestWantStatus(t, "mcp tools/call "+name, status, http.StatusOK, body)
	result := mcpTestResult(t, body)
	isError, _ := result["isError"].(bool)
	text := ""
	if content, ok := result["content"].([]any); ok {
		for _, raw := range content {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if item["type"] == "text" {
				text, _ = item["text"].(string)
				break
			}
		}
	}
	var parsed map[string]any
	if structured, ok := result["structuredContent"].(map[string]any); ok {
		parsed = structured
	} else if text != "" {
		_ = json.Unmarshal([]byte(text), &parsed)
	}
	return parsed, isError, text
}

func (e *mailTestEnv) createMCPToken(name string, scopes []string) (string, string) {
	e.t.Helper()
	body := map[string]any{"name": name}
	if scopes != nil {
		body["scopes"] = scopes
	}
	status, _, raw := e.do(http.MethodPost, "/api/mcp/tokens", body, true, true)
	mailTestWantStatus(e.t, "create mcp token", status, http.StatusOK, raw)
	doc := mailTestJSON(e.t, "create mcp token", raw)
	token, _ := doc["token"].(string)
	meta := mailTestObj(e.t, "created token meta", doc["mcpToken"])
	id, _ := meta["id"].(string)
	if token == "" || id == "" {
		e.t.Fatalf("create token response missing values: %#v", doc)
	}
	if !strings.HasPrefix(token, mcpTokenPrefix) {
		e.t.Fatalf("created token prefix = %q", token)
	}
	return token, id
}

func TestMCPTokensAuthScopesAndStatus(t *testing.T) {
	e := newMailTestEnv(t)

	// Token endpoints require the web session, CSRF and return secrets once.
	status, _, body := e.do(http.MethodPost, "/api/mcp/tokens", map[string]any{"name": "x"}, false, false)
	mailTestWantStatus(t, "create token without session", status, http.StatusUnauthorized, body)
	status, _, body = e.do(http.MethodPost, "/api/mcp/tokens", map[string]any{"name": "x"}, true, false)
	mailTestWantStatus(t, "create token without csrf", status, http.StatusForbidden, body)

	readToken, readID := e.createMCPToken("Reader", nil)
	if raw, err := e.core.Store.MCPTokens().ListTokens(e.ctx); err != nil || len(raw) != 1 || raw[0].ID != readID {
		t.Fatalf("stored token list = %#v err=%v", raw, err)
	}
	sum := sha256.Sum256([]byte(readToken))
	hash := hex.EncodeToString(sum[:])
	stored, err := e.core.Store.MCPTokens().GetTokenByHash(e.ctx, hash)
	if err != nil || stored == nil || stored.ID != readID || len(stored.Scopes) != 1 || stored.Scopes[0] != mcpScopeRead {
		t.Fatalf("stored token lookup = %#v err=%v", stored, err)
	}

	status, _, body = e.do(http.MethodGet, "/api/mcp/tokens", nil, true, false)
	mailTestWantStatus(t, "list tokens", status, http.StatusOK, body)
	if strings.Contains(string(body), readToken) {
		t.Fatalf("token list leaked raw token")
	}
	listDoc := mailTestJSON(t, "list tokens", body)
	if listed, ok := listDoc["tokens"].([]any); !ok || len(listed) != 1 {
		t.Fatalf("token list response = %#v", listDoc)
	}

	// Unauthenticated and invalid bearer requests fail before MCP handling.
	status, header, _ := mcpTestRPCRequest(t, e, "", 1, "initialize", map[string]any{})
	mailTestWantStatus(t, "mcp no token", status, http.StatusUnauthorized, nil)
	if !strings.Contains(header.Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("mcp 401 WWW-Authenticate = %q", header.Get("WWW-Authenticate"))
	}
	status, _, body = mcpTestRPCRequest(t, e, "mcp_invalid_token_value_0123456789", 1, "initialize", map[string]any{})
	mailTestWantStatus(t, "mcp invalid token", status, http.StatusUnauthorized, body)

	mcpTestInitialize(t, e, readToken)
	readNames := mcpTestToolNames(t, e, readToken)
	wantRead := []string{"get_draft", "get_mail_status", "get_message", "get_send_attempt", "get_thread", "list_drafts", "list_messages", "search_messages"}
	if strings.Join(readNames, ",") != strings.Join(wantRead, ",") {
		t.Fatalf("read-scope tools = %v, want %v", readNames, wantRead)
	}
	statusDoc, isErr, text := mcpTestCallTool(t, e, readToken, "get_mail_status", map[string]any{})
	if isErr || statusDoc == nil || statusDoc["ready"] != true {
		t.Fatalf("get_mail_status = %#v isErr=%v text=%s", statusDoc, isErr, text)
	}
	if _, ok := statusDoc["mailboxes"].([]any); !ok {
		t.Fatalf("status missing mailboxes: %#v", statusDoc)
	}

	// A full token exposes all P0/P1 tools plus request_upload_url.
	fullToken, fullID := e.createMCPToken("Full", []string{"read", "triage", "compose", "send"})
	allNames := mcpTestToolNames(t, e, fullToken)
	if len(allNames) != 15 {
		t.Fatalf("full-scope tools count = %d (%v), want 15", len(allNames), allNames)
	}
	for _, want := range []string{"update_messages", "refresh_mailbox", "create_draft", "update_draft", "delete_draft", "request_upload_url", "send_draft"} {
		found := false
		for _, name := range allNames {
			if name == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("full-scope tools missing %q: %v", want, allNames)
		}
	}
	// Scope enforcement at call time also covers a tool omitted by scope.
	status, _, body = mcpTestRPCRequest(t, e, readToken, 9, "tools/call", map[string]any{
		"name":      "create_draft",
		"arguments": map[string]any{"mailboxId": "mb_none"},
	})
	mailTestWantStatus(t, "read token compose tool denied", status, http.StatusOK, body)
	denied := mailTestJSON(t, "denied compose tool", body)
	if denied["error"] == nil {
		t.Fatalf("read token unexpectedly reached compose tool: %#v", denied)
	}

	// Revoking a token invalidates its bearer immediately.
	status, _, body = e.do(http.MethodDelete, "/api/mcp/tokens/"+readID, nil, true, true)
	mailTestWantStatus(t, "revoke read token", status, http.StatusOK, body)
	status, _, body = mcpTestRPCRequest(t, e, readToken, 4, "tools/list", map[string]any{})
	mailTestWantStatus(t, "revoked token", status, http.StatusUnauthorized, body)
	// The other token remains usable.
	if names := mcpTestToolNames(t, e, fullToken); len(names) != 15 {
		t.Fatalf("full token after revocation tools = %v", names)
	}
	status, _, body = e.do(http.MethodDelete, "/api/mcp/tokens/"+fullID, nil, true, true)
	mailTestWantStatus(t, "revoke full token", status, http.StatusOK, body)
}

func TestMCPComposeDraftUploadAndTools(t *testing.T) {
	e := newMailTestEnv(t)
	e.insertMailbox("mb_mcp", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	e.addFolder("mb_mcp", "fld_mcp_inbox", "INBOX", "Inbox", domain.FolderInbox, true)
	received := time.Now().UTC()
	messageID := e.addMessage("mb_mcp", "p1", "Hello thread", "Alice", "alice@example.org", "owner@example.org",
		[]string{"fld_mcp_inbox"}, received, true, false)
	token, _ := e.createMCPToken("Composer", []string{"read", "triage", "compose", "send"})
	mcpTestInitialize(t, e, token)

	// Read tools share the HTTP listing, search and thread query implementations.
	listed, isErr, text := mcpTestCallTool(t, e, token, "list_messages", map[string]any{
		"mailboxId": "mb_mcp",
		"folderId":  "fld_mcp_inbox",
	})
	if isErr || listed == nil {
		t.Fatalf("list_messages isErr=%v text=%s", isErr, text)
	}
	if messages, ok := listed["messages"].([]any); !ok || len(messages) != 1 || listed["source"] != "cache" {
		t.Fatalf("list_messages result = %#v", listed)
	}
	searched, isErr, text := mcpTestCallTool(t, e, token, "search_messages", map[string]any{
		"source":    "cache",
		"mailboxId": "mb_mcp",
		"q":         "Hello thread",
	})
	if isErr || searched == nil {
		t.Fatalf("search_messages isErr=%v text=%s", isErr, text)
	}
	if messages, ok := searched["messages"].([]any); !ok || len(messages) != 1 || searched["total"] != float64(1) {
		t.Fatalf("search_messages result = %#v", searched)
	}
	thread, isErr, text := mcpTestCallTool(t, e, token, "get_thread", map[string]any{
		"messageId":     messageID,
		"includeBodies": false,
	})
	if isErr || thread == nil {
		t.Fatalf("get_thread isErr=%v text=%s", isErr, text)
	}
	if thread["messageCount"] != float64(1) || thread["mailboxId"] != "mb_mcp" {
		t.Fatalf("get_thread result = %#v", thread)
	}

	// create_draft performs server-side draft assembly.
	draft, isErr, text := mcpTestCallTool(t, e, token, "create_draft", map[string]any{
		"mailboxId": "mb_mcp",
		"mode":      "rich",
		"subject":   "Hello MCP",
		"to":        []map[string]any{{"email": "alice@example.org"}},
		"bodyHtml":  "<p>Hi from MCP</p>",
	})
	if isErr || draft == nil {
		t.Fatalf("create_draft isErr=%v text=%s", isErr, text)
	}
	draftID, _ := draft["id"].(string)
	if draftID == "" || draft["version"] != float64(1) || draft["subject"] != "Hello MCP" {
		t.Fatalf("create_draft result = %#v", draft)
	}
	getDraft, isErr, text := mcpTestCallTool(t, e, token, "get_draft", map[string]any{"id": draftID})
	if isErr || getDraft == nil {
		t.Fatalf("get_draft isErr=%v text=%s", isErr, text)
	}
	if inner, ok := getDraft["draft"].(map[string]any); !ok || inner["id"] != draftID {
		t.Fatalf("get_draft result = %#v", getDraft)
	}

	// One-shot upload ticket: attachment + inline image.
	uploadOpts, isErr, text := mcpTestCallTool(t, e, token, "request_upload_url", map[string]any{
		"mailboxId":   "mb_mcp",
		"draftId":     draftID,
		"filename":    "note.txt",
		"contentType": "text/plain",
	})
	if isErr || uploadOpts == nil {
		t.Fatalf("request_upload_url isErr=%v text=%s", isErr, text)
	}
	uploadID, _ := uploadOpts["uploadId"].(string)
	uploadURL, _ := uploadOpts["url"].(string)
	maxBytes, _ := uploadOpts["maxBytes"].(float64)
	if uploadID == "" || uploadOpts["method"] != "PUT" || maxBytes <= 0 {
		t.Fatalf("upload ticket = %#v", uploadOpts)
	}
	_, err := url.Parse(uploadURL)
	if err != nil || !strings.HasPrefix(uploadURL, "https://mail.example.test/api/uploads/ticket/") {
		t.Fatalf("upload url = %q err=%v", uploadURL, err)
	}
	doUpload := func(rawURL, contentType string, data []byte) (int, []byte) {
		t.Helper()
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatalf("parse upload url: %v", err)
		}
		req, err := http.NewRequestWithContext(e.ctx, http.MethodPut, e.srv.URL+u.RequestURI(), bytes.NewReader(data))
		if err != nil {
			t.Fatalf("new upload request: %v", err)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatalf("PUT upload: %v", err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out
	}
	status, body := doUpload(uploadURL, "text/plain", []byte("hello attachment"))
	mailTestWantStatus(t, "put upload ticket", status, http.StatusCreated, body)
	uploadDoc := mailTestJSON(t, "upload response", body)
	upload := mailTestObj(t, "upload object", uploadDoc["upload"])
	if upload["id"] != uploadID || upload["filename"] != "note.txt" || upload["contentType"] != "text/plain" || upload["inline"] != false {
		t.Fatalf("upload response = %#v", upload)
	}
	// Single use: a second PUT is Gone.
	status, body = doUpload(uploadURL, "text/plain", []byte("again"))
	mailTestWantStatus(t, "put used upload ticket", status, http.StatusGone, body)
	// Tickets are opaque: cookies/CSRF are not accepted as authorization, and
	// the raw token is not stored in the issued URL response.
	if strings.Contains(string(body), uploadURL) {
		t.Fatalf("used ticket response leaked URL")
	}

	inlineTicket, isErr, text := mcpTestCallTool(t, e, token, "request_upload_url", map[string]any{
		"mailboxId": "mb_mcp",
		"draftId":   draftID,
		"filename":  "pixel.png",
		"inline":    true,
	})
	if isErr || inlineTicket == nil {
		t.Fatalf("request inline upload isErr=%v text=%s", isErr, text)
	}
	inlineURL, _ := inlineTicket["url"].(string)
	inlineID, _ := inlineTicket["uploadId"].(string)
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 255, G: 10, B: 20, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	status, body = doUpload(inlineURL, "image/png", pngBuf.Bytes())
	mailTestWantStatus(t, "put inline upload", status, http.StatusCreated, body)
	inlineDoc := mailTestObj(t, "inline upload", mailTestJSON(t, "inline upload", body)["upload"])
	if inlineDoc["id"] != inlineID || inlineDoc["inline"] != true || inlineDoc["contentType"] != "image/png" {
		t.Fatalf("inline upload response = %#v", inlineDoc)
	}

	// update_draft patches fields, preserves omitted state, and uses optimistic locking.
	updated, isErr, text := mcpTestCallTool(t, e, token, "update_draft", map[string]any{
		"id":              draftID,
		"expectedVersion": 1,
		"patch": map[string]any{
			"attachmentIds":   []string{uploadID},
			"inlineUploadIds": []string{inlineID},
		},
	})
	if isErr || updated == nil {
		t.Fatalf("update_draft isErr=%v text=%s", isErr, text)
	}
	if updated["version"] != float64(2) || updated["subject"] != "Hello MCP" {
		t.Fatalf("updated draft = %#v", updated)
	}
	attachments, _ := updated["attachmentIds"].([]any)
	inlines, _ := updated["inlineUploadIds"].([]any)
	if len(attachments) != 1 || attachments[0] != uploadID || len(inlines) != 1 || inlines[0] != inlineID {
		t.Fatalf("patched upload refs = %#v %#v", attachments, inlines)
	}

	// Version conflict is a tool error with the current draft embedded.
	_, isErr, text = mcpTestCallTool(t, e, token, "update_draft", map[string]any{
		"id":              draftID,
		"expectedVersion": 1,
		"patch":           map[string]any{"subject": "stale"},
	})
	if !isErr || !strings.Contains(text, `"title":"draft_conflict"`) || !strings.Contains(text, `"version":2`) {
		t.Fatalf("stale update error isErr=%v text=%s", isErr, text)
	}

	// send_draft refuses a stale revision before any provider call.
	_, isErr, text = mcpTestCallTool(t, e, token, "send_draft", map[string]any{
		"id":              draftID,
		"expectedVersion": 1,
		"idempotencyKey":  "send-test-1",
	})
	if !isErr || !strings.Contains(text, `"title":"draft_conflict"`) {
		t.Fatalf("stale send error isErr=%v text=%s", isErr, text)
	}

	// list_drafts and delete_draft round out the compose lifecycle.
	draftsDoc, isErr, text := mcpTestCallTool(t, e, token, "list_drafts", map[string]any{"mailboxId": "mb_mcp"})
	if isErr || draftsDoc == nil {
		t.Fatalf("list_drafts isErr=%v text=%s", isErr, text)
	}
	if list, ok := draftsDoc["drafts"].([]any); !ok || len(list) != 1 {
		t.Fatalf("list_drafts result = %#v", draftsDoc)
	}
	deleteDoc, isErr, text := mcpTestCallTool(t, e, token, "delete_draft", map[string]any{"id": draftID})
	if isErr || deleteDoc == nil || deleteDoc["ok"] != true {
		t.Fatalf("delete_draft isErr=%v text=%s result=%#v", isErr, text, deleteDoc)
	}
	_, isErr, text = mcpTestCallTool(t, e, token, "get_draft", map[string]any{"id": draftID})
	if !isErr || !strings.Contains(text, `"title":"not_found"`) {
		t.Fatalf("deleted draft error isErr=%v text=%s", isErr, text)
	}

	// Triage tool registration and refresh failure mapping (workers paused).
	_, isErr, text = mcpTestCallTool(t, e, token, "refresh_mailbox", map[string]any{"mailboxId": "mb_mcp"})
	if !isErr || !strings.Contains(text, `"title":"workers_paused"`) {
		t.Fatalf("refresh_mailbox error isErr=%v text=%s", isErr, text)
	}
	mutated, isErr, text := mcpTestCallTool(t, e, token, "update_messages", map[string]any{
		"ids": []string{"not-a-message-id"},
		"op":  "read",
	})
	if isErr || mutated == nil {
		t.Fatalf("update_messages isErr=%v text=%s", isErr, text)
	}
	results, _ := mutated["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("update_messages results = %#v", mutated)
	}
}

func TestMCPUploadTicketStoreExpiryAndBounds(t *testing.T) {
	var store uploadTicketStore
	now := time.Now().UTC()
	live := &uploadTicket{tokenHash: "live-hash", mailboxID: "mb", draftID: "dr", uploadID: "upl_1", expiresAt: now.Add(time.Minute)}
	store.issue(live)
	got, status := store.take("live-hash", now)
	if status != "ok" || got == nil || got.uploadID != "upl_1" {
		t.Fatalf("first take = %#v %q", got, status)
	}
	if got, status = store.take("live-hash", now); status != "used" || got != nil {
		t.Fatalf("second take = %#v %q", got, status)
	}
	short := &uploadTicket{tokenHash: "short-hash", expiresAt: now.Add(20 * time.Millisecond)}
	store.issue(short)
	time.Sleep(40 * time.Millisecond)
	if got, status = store.take("short-hash", time.Now().UTC()); status != "expired" || got != nil {
		t.Fatalf("expired take = %#v %q", got, status)
	}
	if got, status = store.take("missing", now); status != "not_found" || got != nil {
		t.Fatalf("missing take = %#v %q", got, status)
	}
	for i := 0; i < mcpMaxUploadTickets+10; i++ {
		store.issue(&uploadTicket{tokenHash: "bulk-" + string(rune('a'+i%26)) + strings.Repeat("x", i%5), expiresAt: now.Add(time.Minute)})
	}
	store.mu.Lock()
	count := len(store.tickets)
	store.mu.Unlock()
	if count > mcpMaxUploadTickets {
		t.Fatalf("ticket store count = %d, cap = %d", count, mcpMaxUploadTickets)
	}
}

func TestMCPComposeOnlyTokenCannotQuoteSourceMessage(t *testing.T) {
	e := newMailTestEnv(t)
	e.insertMailbox("mb_mcp", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	token, _ := e.createMCPToken("DraftOnly", []string{"compose"})
	mcpTestInitialize(t, e, token)
	_, isErr, text := mcpTestCallTool(t, e, token, "create_draft", map[string]any{
		"action":          "forward",
		"sourceMessageId": "mb_missing:source",
		"mailboxId":       "mb_missing",
	})
	if !isErr || !strings.Contains(text, "insufficient_scope") || !strings.Contains(text, "read scope") {
		t.Fatalf("compose-only quote result isErr=%v text=%s", isErr, text)
	}
	// action=new remains available to compose-only tokens.
	if draft, isErr, text := mcpTestCallTool(t, e, token, "create_draft", map[string]any{
		"mailboxId": "mb_mcp",
		"subject":   "Standalone",
		"bodyText":  "hello",
	}); isErr || draft == nil || draft["subject"] != "Standalone" {
		t.Fatalf("compose-only new draft = %#v isErr=%v text=%s", draft, isErr, text)
	}
}

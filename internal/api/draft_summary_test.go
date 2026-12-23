package api

import (
	"net/http"
	"strings"
	"testing"
)

func TestDraftListSummaryContract(t *testing.T) {
	env := wrTestNewEnv(t)

	resp, richDoc := env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
		"mailboxId": env.mailboxID,
		"mode":      "rich",
		"subject":   "Rich summary",
		"to":        []map[string]any{{"name": "Alice", "email": "alice@example.org"}},
		"cc":        []map[string]any{{"email": "cc@example.org"}},
		"bodyHtml":  "<p>Hello <strong>rich</strong> world</p>",
		"quoteHtml": "<blockquote>hidden quote</blockquote>",
		"quoteText": "hidden quote",
		"priority":  "high",
		"fromName":  "Sender",
		"fromEmail": "sender@example.org",
	}, true, env.csrf)
	wrTestWantStatus(t, resp, richDoc, http.StatusOK)
	richID := wrTestString(t, richDoc, "id")

	resp, plainDoc := env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
		"mailboxId": env.mailboxID,
		"mode":      "plain",
		"subject":   "Plain summary",
		"to":        []map[string]any{{"email": "bob@example.org"}},
		"bodyText":  "plain body preview",
	}, true, env.csrf)
	wrTestWantStatus(t, resp, plainDoc, http.StatusOK)
	plainID := wrTestString(t, plainDoc, "id")

	// Sent drafts must not appear in either the full or summary list.
	sent, err := env.core.Store.Drafts().GetDraft(env.ctx, richID)
	if err != nil {
		t.Fatal(err)
	}
	sentCopy := *sent
	sentCopy.ID = "dr_sent_summary_test"
	sentCopy.Status = "sent"
	if err := env.core.Store.Drafts().CreateDraft(env.ctx, &sentCopy); err != nil {
		t.Fatal(err)
	}

	listByID := func(doc map[string]any) map[string]map[string]any {
		t.Helper()
		items := wrTestArray(t, doc, "drafts")
		if len(items) != 2 {
			t.Fatalf("drafts len = %d, want 2: %#v", len(items), items)
		}
		out := make(map[string]map[string]any, len(items))
		for _, raw := range items {
			entry, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("draft entry = %#v", raw)
			}
			out[wrTestString(t, entry, "id")] = entry
		}
		return out
	}

	resp, fullDoc := env.jsonCall(http.MethodGet, "/api/drafts?mailboxId="+env.mailboxID, nil, true, "")
	wrTestWantStatus(t, resp, fullDoc, http.StatusOK)
	full := listByID(fullDoc)
	fullRich := full[richID]
	if fullRich == nil {
		t.Fatalf("full list missing rich draft: %#v", full)
	}
	if body, _ := fullRich["bodyHtml"].(string); !strings.Contains(body, "<strong>rich</strong>") {
		t.Fatalf("full list bodyHtml = %#v", fullRich["bodyHtml"])
	}
	if fullRich["quoteText"] != "hidden quote" {
		t.Fatalf("full list quoteText = %#v", fullRich["quoteText"])
	}
	if _, ok := fullRich["preview"]; ok {
		t.Fatalf("full list unexpectedly has preview: %#v", fullRich["preview"])
	}

	resp, summaryDoc := env.jsonCall(http.MethodGet, "/api/drafts?mailboxId="+env.mailboxID+"&summary=true", nil, true, "")
	wrTestWantStatus(t, resp, summaryDoc, http.StatusOK)
	summary := listByID(summaryDoc)
	for id, entry := range summary {
		for _, field := range []string{"bodyHtml", "bodyText", "quoteHtml", "quoteText"} {
			if _, ok := entry[field]; ok {
				t.Fatalf("summary %s unexpectedly includes %s: %#v", id, field, entry[field])
			}
		}
		_ = wrTestArray(t, entry, "to")
		_ = wrTestArray(t, entry, "cc")
		_ = wrTestArray(t, entry, "bcc")
		preview, ok := entry["preview"].(string)
		if !ok || preview == "" {
			t.Fatalf("summary %s preview = %#v", id, entry["preview"])
		}
	}
	richSummary := summary[richID]
	if richSummary["subject"] != "Rich summary" || richSummary["priority"] != "high" ||
		richSummary["fromName"] != "Sender" || richSummary["fromEmail"] != "sender@example.org" {
		t.Fatalf("summary rich header = %#v", richSummary)
	}
	preview := richSummary["preview"].(string)
	if strings.Contains(preview, "<") || !strings.Contains(preview, "Hello rich world") {
		t.Fatalf("rich summary preview = %q", preview)
	}
	if strings.Contains(preview, "hidden quote") {
		t.Fatalf("rich summary preview leaked quote: %q", preview)
	}
	if plainSummary := summary[plainID]; plainSummary["preview"] != "plain body preview" {
		t.Fatalf("plain summary preview = %#v", plainSummary["preview"])
	}

	resp, missingDoc := env.jsonCall(http.MethodGet, "/api/drafts?mailboxId=missing&summary=true", nil, true, "")
	wrTestWantStatus(t, resp, missingDoc, http.StatusNotFound)
	if missingDoc["title"] != "not_found" {
		t.Fatalf("missing mailbox title = %#v", missingDoc["title"])
	}
}

package api

import (
	"net/http"
	"testing"
)

func draftOptionsWantFieldError(t *testing.T, doc map[string]any, field string) {
	t.Helper()
	errs, ok := doc["errors"].([]any)
	if !ok {
		t.Fatalf("response errors missing: %#v", doc)
	}
	for _, item := range errs {
		if entry, ok := item.(map[string]any); ok && entry["field"] == field {
			return
		}
	}
	t.Fatalf("validation errors missing field %q: %#v", field, errs)
}

func TestDraftOptionsAPI(t *testing.T) {
	env := wrTestNewEnv(t)

	resp, doc := env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
		"mailboxId":      env.mailboxID,
		"mode":           "rich",
		"subject":        "Options",
		"to":             []map[string]any{{"email": "alice@example.org"}},
		"bodyHtml":       "<p>Hello</p>",
		"fromName":       "  Alice Sender  ",
		"fromEmail":      "sender@Sender.Example",
		"priority":       "high",
		"requestReceipt": true,
	}, true, env.csrf)
	wrTestWantStatus(t, resp, doc, http.StatusOK)
	draftID := wrTestString(t, doc, "id")
	if doc["fromName"] != "Alice Sender" || doc["fromEmail"] != "sender@sender.example" ||
		doc["priority"] != "high" || doc["requestReceipt"] != true {
		t.Fatalf("created draft options = %#v", doc)
	}

	resp, doc = env.jsonCall(http.MethodGet, "/api/drafts/"+draftID, nil, true, "")
	wrTestWantStatus(t, resp, doc, http.StatusOK)
	got := wrTestMap(t, doc, "draft")
	if got["fromName"] != "Alice Sender" || got["fromEmail"] != "sender@sender.example" ||
		got["priority"] != "high" || got["requestReceipt"] != true {
		t.Fatalf("got draft options = %#v", got)
	}

	resp, doc = env.jsonCall(http.MethodPut, "/api/drafts/"+draftID, map[string]any{
		"expectedVersion": 1,
		"mailboxId":       env.mailboxID,
		"mode":            "rich",
		"subject":         "Options 2",
		"to":              []map[string]any{{"email": "alice@example.org"}},
		"bodyHtml":        "<p>Hello again</p>",
		"fromName":        "Bob Sender",
		"fromEmail":       "bob@Other.Example",
		"priority":        "low",
		"requestReceipt":  false,
	}, true, env.csrf)
	wrTestWantStatus(t, resp, doc, http.StatusOK)
	if doc["version"] != float64(2) || doc["fromName"] != "Bob Sender" ||
		doc["fromEmail"] != "bob@other.example" || doc["priority"] != "low" {
		t.Fatalf("updated draft options = %#v", doc)
	}

	resp, doc = env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
		"mailboxId": env.mailboxID,
		"mode":      "rich",
		"to":        []map[string]any{{"email": "alice@example.org"}},
		"fromEmail": "not-an-address",
	}, true, env.csrf)
	wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
	draftOptionsWantFieldError(t, doc, "fromEmail")

	resp, doc = env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
		"mailboxId": env.mailboxID,
		"mode":      "rich",
		"to":        []map[string]any{{"email": "alice@example.org"}},
		"priority":  "urgent",
	}, true, env.csrf)
	wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
	draftOptionsWantFieldError(t, doc, "priority")

	resp, doc = env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
		"mailboxId": env.mailboxID,
		"mode":      "rich",
		"to":        []map[string]any{{"email": "alice@example.org"}},
		"fromName":  "Alice\r\nBcc: evil@example.org",
	}, true, env.csrf)
	wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
	draftOptionsWantFieldError(t, doc, "fromName")

	resp, doc = env.jsonCall(http.MethodPut, "/api/drafts/"+draftID, map[string]any{
		"expectedVersion": 2,
		"mailboxId":       env.mailboxID,
		"mode":            "rich",
		"to":              []map[string]any{{"email": "alice@example.org"}},
		"priority":        "urgent",
	}, true, env.csrf)
	wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
	draftOptionsWantFieldError(t, doc, "priority")
}

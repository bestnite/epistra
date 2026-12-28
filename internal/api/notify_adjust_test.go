package api

import (
	"net/http"
	"testing"

	"mail/internal/domain"
	"mail/internal/notifications"
	"mail/internal/settings"
)

func TestNotifyAdjustRulesAPI(t *testing.T) {
	f := newNotifyTestFixture(t)
	f.makeFresh(t)
	ntfy := f.addDestination(&domain.Destination{
		ID: "dst_adjust_ntfy", Name: "Phone", Kind: notifications.KindNtfy, Enabled: true,
		PrivacyMax: notifications.PrivacyFull, Endpoint: "https://ntfy.example", Topic: "alerts",
		Priority: 3, TitleFormat: "{mailbox_label}", ClickLink: true,
	})
	hook := f.addDestination(&domain.Destination{
		ID: "dst_adjust_hook", Name: "Hook", Kind: notifications.KindWebhook, Enabled: true,
		PrivacyMax: notifications.PrivacySubject, Endpoint: "https://hook.example/adjust",
	})
	f.setGlobalSettings(map[string]any{
		settings.KeyNotifyEnabled:    true,
		settings.KeyNotifyUnreadOnly: true,
		settings.KeyNotifyCatchUp:    24,
		settings.KeyNotifyFallback:   []string{ntfy.ID},
	})

	status, _, body := f.mutate(http.MethodPost, "/api/notifications/rules", map[string]any{
		"action": "adjust", "mailboxId": f.mailbox.ID,
		"targets": []map[string]any{{
			"destinationId": ntfy.ID,
			"priority":      5,
			"privacyMax":    "subject",
			"titleFormat":   "{from}: {subject}",
			"disableLink":   true,
		}},
	})
	notifyTestExpect(t, "create adjust rule", status, http.StatusOK, body)
	adjustRule := notifyTestDecode(t, "create adjust rule", body)
	adjustID := notifyTestStr(t, "create adjust rule", adjustRule, "id")
	if adjustRule["action"] != "adjust" || adjustRule["mailboxId"] != f.mailbox.ID {
		t.Fatalf("adjust rule = %#v", adjustRule)
	}
	targets := notifyTestArray(t, "create adjust rule", adjustRule, "targets")
	if len(targets) != 1 {
		t.Fatalf("adjust targets = %#v", targets)
	}
	target := targets[0].(map[string]any)
	if target["destinationId"] != ntfy.ID || int(target["priority"].(float64)) != 5 ||
		target["privacyMax"] != "subject" || target["titleFormat"] != "{from}: {subject}" ||
		!notifyTestBool(t, "adjust target", target, "disableLink") {
		t.Fatalf("adjust target = %#v", target)
	}
	if ids := notifyTestStringSlice(t, "adjust destinationIds", adjustRule["destinationIds"]); len(ids) != 1 || ids[0] != ntfy.ID {
		t.Fatalf("adjust legacy destinationIds view = %#v", ids)
	}

	status, _, body = f.mutate(http.MethodPost, "/api/notifications/rules", map[string]any{
		"action": "adjust", "mailboxId": f.mailbox.ID, "matchSubjectContains": []string{"muted"},
		"targets": []map[string]any{{"destinationId": ntfy.ID, "suppress": true}},
	})
	notifyTestExpect(t, "create suppress rule", status, http.StatusOK, body)
	suppressID := notifyTestStr(t, "create suppress rule", notifyTestDecode(t, "create suppress rule", body), "id")

	// Validation covers target overrides and kind compatibility.
	invalidCases := []struct {
		label string
		rule  map[string]any
	}{
		{"adjust without targets", map[string]any{"action": "adjust"}},
		{"adjust without override", map[string]any{"action": "adjust", "targets": []map[string]any{{"destinationId": ntfy.ID}}}},
		{"adjust priority on webhook", map[string]any{"action": "adjust", "targets": []map[string]any{{"destinationId": hook.ID, "priority": 5}}}},
		{"adjust title on webhook", map[string]any{"action": "adjust", "targets": []map[string]any{{"destinationId": hook.ID, "titleFormat": "{subject}"}}}},
		{"notify suppress", map[string]any{"action": "notify", "targets": []map[string]any{{"destinationId": ntfy.ID, "suppress": true}}}},
		{"priority out of range", map[string]any{"action": "notify", "targets": []map[string]any{{"destinationId": ntfy.ID, "priority": 6}}}},
		{"duplicate target", map[string]any{"action": "notify", "targets": []map[string]any{{"destinationId": ntfy.ID}, {"destinationId": ntfy.ID}}}},
	}
	for _, tc := range invalidCases {
		status, _, body = f.mutate(http.MethodPost, "/api/notifications/rules", tc.rule)
		notifyTestExpect(t, tc.label, status, http.StatusUnprocessableEntity, body)
		if fields := notifyTestFieldErrors(t, tc.label, body); fields["targets"] == "" {
			t.Fatalf("%s errors = %#v", tc.label, fields)
		}
	}

	// A legacy client updating only destinationIds keeps overrides already
	// stored for the same target id.
	status, _, body = f.mutate(http.MethodPut, "/api/notifications/rules/"+adjustID, map[string]any{
		"enabled": true, "action": "adjust", "mailboxId": f.mailbox.ID,
		"destinationIds": []string{ntfy.ID},
	})
	notifyTestExpect(t, "legacy update keeps overrides", status, http.StatusOK, body)
	updated := notifyTestDecode(t, "legacy update keeps overrides", body)
	updatedTargets := notifyTestArray(t, "legacy update keeps overrides", updated, "targets")
	if len(updatedTargets) != 1 {
		t.Fatalf("legacy update targets = %#v", updatedTargets)
	}
	updatedTarget := updatedTargets[0].(map[string]any)
	if int(updatedTarget["priority"].(float64)) != 5 || updatedTarget["privacyMax"] != "subject" {
		t.Fatalf("legacy update wiped overrides: %#v", updatedTarget)
	}

	preview := func(label, subject string) map[string]any {
		t.Helper()
		status, _, body := f.mutate(http.MethodPost, "/api/notifications/rules/preview", map[string]any{
			"event": map[string]any{
				"mailboxId": f.mailbox.ID,
				"from":      "Billing <billing@example.org>",
				"subject":   subject,
				"unread":    true,
			},
		})
		notifyTestExpect(t, label, status, http.StatusOK, body)
		return notifyTestDecode(t, label, body)
	}

	doc := preview("adjust preview", "Invoice ready")
	if doc["decision"] != "notify" {
		t.Fatalf("adjust preview decision = %#v", doc)
	}
	selected := notifyTestArray(t, "adjust preview", doc, "selectedDestinations")
	if len(selected) != 1 {
		t.Fatalf("adjust preview selected = %#v", selected)
	}
	sel := selected[0].(map[string]any)
	if sel["id"] != ntfy.ID || sel["privacyMax"] != "subject" || int(sel["priority"].(float64)) != 5 ||
		sel["titleFormat"] != "{from}: {subject}" || sel["clickLink"] != false ||
		sel["title"] != "Billing <billing@example.org>: Invoice ready" {
		t.Fatalf("adjust preview effective target = %#v", sel)
	}
	allowed := notifyTestStringSlice(t, "adjust preview allowed", sel["allowedFields"])
	if len(allowed) != 3 || allowed[0] != "mailbox_label" || allowed[1] != "from" || allowed[2] != "subject" {
		t.Fatalf("adjust preview allowedFields = %#v", allowed)
	}

	doc = preview("suppress preview", "muted invoice")
	if doc["decision"] != "mute" {
		t.Fatalf("suppress preview decision = %#v", doc)
	}
	if deciding := notifyTestMap(t, "suppress preview", doc, "decidingRule"); deciding["id"] != suppressID {
		t.Fatalf("suppress decidingRule = %#v", deciding)
	}
	if selected = notifyTestArray(t, "suppress preview", doc, "selectedDestinations"); len(selected) != 0 {
		t.Fatalf("suppress preview selected = %#v", selected)
	}
	skipped := notifyTestArray(t, "suppress preview", doc, "skippedTargets")
	if len(skipped) != 1 || skipped[0].(map[string]any)["id"] != ntfy.ID || skipped[0].(map[string]any)["reason"] != "suppressed" {
		t.Fatalf("suppress preview skipped = %#v", skipped)
	}
}

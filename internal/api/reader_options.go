package api

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"mail/internal/app"
	"mail/internal/reader"
	"mail/internal/settings"
)

// readerSettings mirrors the Effective shape used by ReaderPane.svelte. Only
// these reader presentation preferences are exposed; the full settings
// snapshot is never returned.
type readerSettings struct {
	ShowUnsub         bool   `json:"showUnsub"`
	ShowCode          bool   `json:"showCode"`
	ShowSender        bool   `json:"showSender"`
	ShowSummaryAction bool   `json:"showSummaryAction"`
	OneClick          bool   `json:"oneClick"`
	CodeDetect        bool   `json:"codeDetect"`
	MarkReadPolicy    string `json:"markReadPolicy"`
	MarkReadDelay     int    `json:"markReadDelay"`
	AskExternal       bool   `json:"askExternal"`
	WarnLinks         bool   `json:"warnLinks"`
	ReceiptPolicy     string `json:"receiptPolicy"`
	DateFormat        string `json:"dateFormat"`
	RelativeDates     bool   `json:"relativeDates"`
	TimeZone          string `json:"timeZone"`
}

// defaultReaderSettings matches defaultEffective in ReaderPane.svelte.
func defaultReaderSettings() readerSettings {
	return readerSettings{
		ShowUnsub:         true,
		ShowCode:          true,
		ShowSender:        true,
		ShowSummaryAction: true,
		OneClick:          true,
		CodeDetect:        true,
		MarkReadPolicy:    "delay",
		MarkReadDelay:     2,
		AskExternal:       false,
		WarnLinks:         true,
		ReceiptPolicy:     "never",
		DateFormat:        "yyyy-MM-dd HH:mm",
		RelativeDates:     true,
		TimeZone:          "",
	}
}

// readerSettingsFromSnapshot maps resolved effective settings the same way
// ReaderPane's loadEffective does.
func readerSettingsFromSnapshot(snap *settings.Snapshot) readerSettings {
	out := defaultReaderSettings()
	if snap == nil || len(snap.Items) == 0 {
		return out
	}
	boolValue := func(key string, fallback bool) bool {
		item, ok := snap.Items[key]
		if !ok || len(item.Value) == 0 {
			return fallback
		}
		var v bool
		if err := json.Unmarshal(item.Value, &v); err != nil {
			return fallback
		}
		return v
	}
	stringValue := func(key string, fallback string) string {
		item, ok := snap.Items[key]
		if !ok || len(item.Value) == 0 || bytes.Equal(bytes.TrimSpace(item.Value), []byte("null")) {
			return fallback
		}
		var v string
		if err := json.Unmarshal(item.Value, &v); err != nil {
			return fallback
		}
		return v
	}
	intValue := func(key string, fallback int) int {
		item, ok := snap.Items[key]
		if !ok || len(item.Value) == 0 {
			return fallback
		}
		if bytes.Equal(bytes.TrimSpace(item.Value), []byte("null")) {
			return 0
		}
		var v int
		if err := json.Unmarshal(item.Value, &v); err != nil {
			return fallback
		}
		return v
	}

	out.ShowUnsub = boolValue(settings.KeyShowUnsubscribe, out.ShowUnsub)
	out.ShowCode = boolValue(settings.KeyShowCodeCopy, out.ShowCode)
	out.ShowSender = boolValue(settings.KeyShowSenderActions, out.ShowSender)
	out.ShowSummaryAction = boolValue(settings.KeyShowSummaryAction, out.ShowSummaryAction)
	out.OneClick = boolValue(settings.KeyOneClickEnabled, out.OneClick)
	out.CodeDetect = boolValue(settings.KeyCodeDetection, out.CodeDetect)
	out.MarkReadPolicy = stringValue(settings.KeyMarkReadPolicy, out.MarkReadPolicy)
	out.MarkReadDelay = intValue(settings.KeyMarkReadDelay, out.MarkReadDelay)
	out.AskExternal = boolValue(settings.KeyAskExternal, out.AskExternal)
	out.WarnLinks = boolValue(settings.KeyWarnLinks, out.WarnLinks)
	out.ReceiptPolicy = stringValue(settings.KeyReceiptPolicy, out.ReceiptPolicy)
	out.DateFormat = stringValue(settings.KeyDateFormat, out.DateFormat)
	out.RelativeDates = boolValue(settings.KeyRelativeDates, out.RelativeDates)
	out.TimeZone = stringValue(settings.KeyTimeZone, out.TimeZone)
	return out
}

// loadReaderSettings reads one resolved settings snapshot for the mailbox.
// It returns nil when settings cannot be resolved so the Web response omits
// the field and the client falls back to its existing settings fetch rather
// than applying defaults that could delay auto-read or relax privacy.
func loadReaderSettings(ctx context.Context, core *app.Core, mailboxID string) *readerSettings {
	mailboxID = strings.TrimSpace(mailboxID)
	if core == nil || core.Settings == nil || mailboxID == "" {
		return nil
	}
	snap, err := core.Settings.Snapshot(ctx, mailboxID)
	if err != nil || snap == nil {
		return nil
	}
	resolved := readerSettingsFromSnapshot(snap)
	return &resolved
}

// hasTemporaryGrant reports whether the viewer includes a one-time remote
// content grant, or whether the reader session still holds an active grant
// for this message that the Web client must revoke instead of caching.
func hasTemporaryGrant(detail *reader.Detail, activeGrant bool) bool {
	if activeGrant {
		return true
	}
	if detail == nil {
		return false
	}
	for _, site := range detail.Viewer.Remote.Sites {
		if site.OneTimeGranted {
			return true
		}
	}
	for _, img := range detail.Viewer.Remote.Images {
		for _, reason := range strings.Split(img.Reason, ",") {
			if strings.TrimSpace(reason) == "one_time_grant" {
				return true
			}
		}
	}
	return false
}

// wrDraftSignature is the subset of the effective compose.signature setting
// needed to initialize a new compose view.
type wrDraftSignature struct {
	HTML string `json:"html"`
	Text string `json:"text"`
}

// parseDraftSignature mirrors ComposePage.fetchSignature parsing: the value
// may be an object or a JSON-encoded string containing an object.
func parseDraftSignature(raw json.RawMessage) wrDraftSignature {
	var empty wrDraftSignature
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return empty
	}
	var value any
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return empty
	}
	if encoded, ok := value.(string); ok {
		var parsed any
		if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
			return empty
		}
		value = parsed
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return empty
	}
	var out wrDraftSignature
	if html, ok := obj["html"].(string); ok {
		out.HTML = html
	}
	if text, ok := obj["text"].(string); ok {
		out.Text = text
	}
	return out
}

// loadDraftSignature resolves the effective compose.signature for mailboxID.
// ok is false when the setting could not be read so callers can omit the field
// instead of failing an already completed draft creation.
func loadDraftSignature(ctx context.Context, core *app.Core, mailboxID string) (wrDraftSignature, bool) {
	mailboxID = strings.TrimSpace(mailboxID)
	if core == nil || core.Settings == nil || mailboxID == "" {
		return wrDraftSignature{}, false
	}
	raw, err := core.Settings.Effective(ctx, mailboxID, settings.KeySignature)
	if err != nil {
		return wrDraftSignature{}, false
	}
	return parseDraftSignature(raw), true
}

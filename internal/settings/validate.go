package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"

	"mail/internal/domain"
)

const (
	maxSignatureHTMLBytes      = 64 << 10
	maxSignatureTextBytes      = 16 << 10
	maxSignatureInlineUploads  = 50
	maxSignatureUploadIDLength = 128
)

var forbiddenSignatureTags = map[string]bool{
	"script": true, "iframe": true, "object": true, "embed": true,
	"style": true, "link": true, "meta": true, "base": true,
	"form": true, "frame": true, "frameset": true, "applet": true,
}

type signatureValue struct {
	HTML            string   `json:"html"`
	Text            string   `json:"text"`
	InlineUploadIDs []string `json:"inlineUploadIds"`
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// normalizeScope validates a scope and owner pair, returning the canonical
// scope and owner id ("global" for global scope).
func (s *Service) normalizeScope(ctx context.Context, scope Scope, ownerID string) (Scope, string, *domain.ValidationError) {
	switch scope {
	case ScopeGlobal:
		if ownerID != "" && ownerID != "global" {
			return "", "", fieldValidation("ownerId", "global owner must be \"global\" or empty")
		}
		return ScopeGlobal, "global", nil
	case ScopeMailbox:
		ownerID = strings.TrimSpace(ownerID)
		if ownerID == "" {
			return "", "", fieldValidation("ownerId", "mailbox owner id is required")
		}
		ok, err := s.mailboxExists(ctx, ownerID)
		if err != nil {
			return "", "", fieldValidation("ownerId", "could not verify mailbox owner")
		}
		if !ok {
			return "", "", fieldValidation("ownerId", "mailbox does not exist")
		}
		return ScopeMailbox, ownerID, nil
	default:
		return "", "", fieldValidation("scope", "scope must be \"global\" or \"mailbox\"")
	}
}

func fieldValidation(field, msg string) *domain.ValidationError {
	return &domain.ValidationError{Fields: []domain.FieldError{{Field: field, Message: msg}}}
}

func validationFromFields(fields []domain.FieldError) *domain.ValidationError {
	return &domain.ValidationError{Fields: fields}
}

func (s *Service) validationContext() (domain.SettingRepo, domain.MailboxRepo, domain.DestinationRepo, domain.RuleRepo) {
	if s == nil || s.st == nil {
		return nil, nil, nil, nil
	}
	return s.st.Settings(), s.st.Mailboxes(), s.st.Destinations(), s.st.Rules()
}

func (s *Service) mailboxExists(ctx context.Context, id string) (bool, error) {
	_, mbRepo, _, _ := s.validationContext()
	if mbRepo == nil {
		if s == nil || s.st == nil {
			return false, nil
		}
		return true, nil
	}
	_, err := mbRepo.GetMailbox(ctx, id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	return false, err
}

func (s *Service) destinationExists(ctx context.Context, id string) (bool, error) {
	_, _, destRepo, _ := s.validationContext()
	if destRepo == nil {
		if s == nil || s.st == nil {
			return true, nil
		}
		return true, nil
	}
	_, err := destRepo.GetDestination(ctx, id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	return false, err
}

// validateValue checks raw against the definition and returns the canonical
// JSON encoding to store. Errors are plain user-facing field messages.
func (s *Service) validateValue(ctx context.Context, def Definition, raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("value is required")
	}
	if !json.Valid(trimmed) {
		return nil, errors.New("value must be valid JSON")
	}
	switch def.Kind {
	case KindString:
		v, err := decodeString(trimmed)
		if err != nil {
			return nil, err
		}
		if err := validateStringSetting(ctx, s, def, v); err != nil {
			return nil, err
		}
		return rawJSON(v), nil
	case KindInt:
		v, err := decodeInt(trimmed)
		if err != nil {
			return nil, err
		}
		if def.Min != nil && v < *def.Min {
			return nil, fmt.Errorf("must be at least %d", *def.Min)
		}
		if def.Max != nil && v > *def.Max {
			return nil, fmt.Errorf("must be at most %d", *def.Max)
		}
		return rawJSON(v), nil
	case KindBool:
		v, err := decodeBool(trimmed)
		if err != nil {
			return nil, err
		}
		return rawJSON(v), nil
	case KindStringList:
		list, err := decodeStringList(trimmed)
		if err != nil {
			return nil, err
		}
		if err := validateStringListSetting(ctx, s, def, list); err != nil {
			return nil, err
		}
		if list == nil {
			list = []string{}
		}
		return rawJSON(list), nil
	case KindSignature:
		return validateSignatureValue(trimmed)
	case KindExceptions:
		if err := validateExceptionsShape(trimmed); err != nil {
			return nil, err
		}
		return append(json.RawMessage(nil), trimmed...), nil
	case KindJSON:
		return append(json.RawMessage(nil), trimmed...), nil
	default:
		return nil, errors.New("unsupported setting kind")
	}
}

func decodeString(raw json.RawMessage) (string, error) {
	if isJSONNull(raw) {
		return "", errors.New("must be a string")
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", errors.New("must be a string")
	}
	return v, nil
}

func decodeInt(raw json.RawMessage) (int, error) {
	if isJSONNull(raw) {
		return 0, errors.New("must be an integer")
	}
	var v int
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, errors.New("must be an integer")
	}
	return v, nil
}

func decodeBool(raw json.RawMessage) (bool, error) {
	if isJSONNull(raw) {
		return false, errors.New("must be a boolean")
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, errors.New("must be a boolean")
	}
	return v, nil
}

func decodeStringList(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || raw[0] != '[' {
		return nil, errors.New("must be a list of strings")
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil, errors.New("must be a list of strings")
	}
	out := make([]string, 0, len(elems))
	for _, elem := range elems {
		elem = bytes.TrimSpace(elem)
		if len(elem) == 0 || elem[0] != '"' {
			return nil, errors.New("must be a list of strings")
		}
		var v string
		if err := json.Unmarshal(elem, &v); err != nil {
			return nil, errors.New("must be a list of strings")
		}
		out = append(out, v)
	}
	return out, nil
}

func validateStringSetting(ctx context.Context, s *Service, def Definition, v string) error {
	if len(def.Enum) > 0 {
		found := false
		for _, allowed := range def.Enum {
			if v == allowed {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("must be one of: %s", strings.Join(def.Enum, ", "))
		}
	}
	switch def.Key {
	case KeyTimeZone:
		if v == "" {
			return nil
		}
		if strings.TrimSpace(v) != v {
			return errors.New("time zone must be an IANA zone name or empty")
		}
		if v == "Local" {
			return errors.New("time zone must be an IANA zone name or empty")
		}
		if _, err := time.LoadLocation(v); err != nil {
			return errors.New("time zone must be a valid IANA zone name or empty")
		}
	case KeyDefaultMailbox:
		if v == "" {
			return nil
		}
		if strings.TrimSpace(v) != v {
			return errors.New("default mailbox id is invalid")
		}
		if s == nil || s.st == nil {
			return nil
		}
		if s.st.Mailboxes() == nil {
			return nil
		}
		ok, err := s.mailboxExists(ctx, v)
		if err != nil {
			return errors.New("could not verify default mailbox")
		}
		if !ok {
			return errors.New("default mailbox does not exist")
		}
	}
	return nil
}

func validateStringListSetting(ctx context.Context, s *Service, def Definition, list []string) error {
	if def.Key != KeyNotifyFallback {
		return nil
	}
	hasRepo := false
	if s != nil && s.st != nil && s.st.Destinations() != nil {
		hasRepo = true
	}
	for _, id := range list {
		if id == "" || strings.TrimSpace(id) != id || strings.ContainsRune(id, '\x00') {
			return errors.New("destination id is invalid")
		}
		if hasRepo {
			ok, err := s.destinationExists(ctx, id)
			if err != nil {
				return errors.New("could not verify notification destination")
			}
			if !ok {
				return fmt.Errorf("notification destination %q does not exist", id)
			}
		}
	}
	return nil
}

func validateSignatureValue(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || raw[0] != '{' {
		return nil, errors.New("signature must be an object with html, text and inlineUploadIds")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var sig signatureValue
	if err := dec.Decode(&sig); err != nil {
		return nil, errors.New("signature must be an object with html, text and inlineUploadIds")
	}
	if err := ensureJSONEOF(dec); err != nil {
		return nil, errors.New("signature contains trailing data")
	}
	if len(sig.HTML) > maxSignatureHTMLBytes {
		return nil, fmt.Errorf("signature html exceeds %d bytes", maxSignatureHTMLBytes)
	}
	if len(sig.Text) > maxSignatureTextBytes {
		return nil, fmt.Errorf("signature text exceeds %d bytes", maxSignatureTextBytes)
	}
	if err := validateSignatureHTML(sig.HTML); err != nil {
		return nil, err
	}
	if len(sig.InlineUploadIDs) > maxSignatureInlineUploads {
		return nil, fmt.Errorf("signature may reference at most %d inline uploads", maxSignatureInlineUploads)
	}
	seen := make(map[string]bool, len(sig.InlineUploadIDs))
	for _, id := range sig.InlineUploadIDs {
		if id == "" || strings.TrimSpace(id) != id {
			return nil, errors.New("signature inline upload id is invalid")
		}
		if len(id) > maxSignatureUploadIDLength {
			return nil, errors.New("signature inline upload id is too long")
		}
		if strings.IndexFunc(id, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return nil, errors.New("signature inline upload id is invalid")
		}
		if seen[id] {
			return nil, errors.New("signature inline upload ids must be unique")
		}
		seen[id] = true
	}
	if sig.InlineUploadIDs == nil {
		sig.InlineUploadIDs = []string{}
	}
	return rawJSON(sig), nil
}

func ensureJSONEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("trailing JSON")
		}
		return err
	}
	return nil
}

func validateSignatureHTML(s string) error {
	z := html.NewTokenizer(strings.NewReader(s))
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if z.Err() == io.EOF {
				return nil
			}
			return errors.New("signature html is not valid markup")
		case html.StartTagToken, html.SelfClosingTagToken, html.EndTagToken:
			tagBytes, hasAttr := z.TagName()
			tag := strings.ToLower(string(tagBytes))
			if forbiddenSignatureTags[tag] {
				return fmt.Errorf("signature html may not contain <%s>", tag)
			}
			for hasAttr {
				keyBytes, valBytes, more := z.TagAttr()
				attr := strings.ToLower(string(keyBytes))
				val := strings.TrimSpace(string(valBytes))
				if strings.HasPrefix(attr, "on") {
					return fmt.Errorf("signature html may not contain event handler attribute %s", attr)
				}
				switch attr {
				case "src", "background", "poster", "xlink:href":
					if isRemoteSignatureURL(val) {
						return errors.New("signature html may not load remote resources")
					}
				case "srcset":
					if srcsetHasRemoteURL(val) {
						return errors.New("signature html may not load remote resources")
					}
				case "href":
					if isUnsafeSignatureLink(val) {
						return errors.New("signature html contains an unsafe link")
					}
				case "style":
					lower := strings.ToLower(val)
					if strings.Contains(lower, "@import") || (strings.Contains(lower, "url(") && (strings.Contains(lower, "http://") || strings.Contains(lower, "https://") || strings.Contains(lower, "//"))) {
						return errors.New("signature html may not load remote styles")
					}
				}
				hasAttr = more
			}
		}
	}
}

func isRemoteSignatureURL(raw string) bool {
	v := strings.TrimSpace(strings.ToLower(raw))
	if v == "" {
		return false
	}
	for _, prefix := range []string{"http://", "https://", "ftp://", "ftps://", "ws://", "wss://", "//"} {
		if strings.HasPrefix(v, prefix) {
			return true
		}
	}
	return false
}

func srcsetHasRemoteURL(raw string) bool {
	for _, candidate := range strings.Split(raw, ",") {
		fields := strings.Fields(candidate)
		if len(fields) > 0 && isRemoteSignatureURL(fields[0]) {
			return true
		}
	}
	return false
}

func isUnsafeSignatureLink(raw string) bool {
	var b strings.Builder
	for _, r := range strings.ToLower(raw) {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			continue
		}
		b.WriteRune(r)
	}
	v := b.String()
	return strings.HasPrefix(v, "javascript:") || strings.HasPrefix(v, "vbscript:") || strings.HasPrefix(v, "data:text/html")
}

func validateExceptionsShape(raw json.RawMessage) error {
	if len(raw) == 0 || raw[0] != '{' {
		return errors.New("exceptions must be an object")
	}
	var pe domain.PrivacyExceptions
	if err := json.Unmarshal(raw, &pe); err != nil {
		return errors.New("exceptions must be an object with global and byMailbox")
	}
	for _, ex := range pe.Global {
		if _, err := normalizeException(ex); err != nil {
			return err
		}
	}
	for _, list := range pe.ByMailbox {
		for _, ex := range list {
			if _, err := normalizeException(ex); err != nil {
				return err
			}
		}
	}
	return nil
}

// normalizeException validates an exception type/decision/value and returns its
// canonical form.
func normalizeException(ex domain.PrivacyException) (domain.PrivacyException, error) {
	typ := strings.ToLower(strings.TrimSpace(ex.Type))
	decision := strings.ToLower(strings.TrimSpace(ex.Decision))
	switch typ {
	case "sender", "sender_domain", "resource_origin":
	default:
		return domain.PrivacyException{}, fieldValidation("type", "exception type must be sender, sender_domain or resource_origin")
	}
	switch decision {
	case "allow", "block":
	default:
		return domain.PrivacyException{}, fieldValidation("decision", "decision must be allow or block")
	}
	value, err := normalizeExceptionValue(typ, ex.Value)
	if err != nil {
		return domain.PrivacyException{}, fieldValidation("value", err.Error())
	}
	return domain.PrivacyException{Type: typ, Value: value, Decision: decision}, nil
}

func normalizeExceptionValue(typ, raw string) (string, error) {
	switch typ {
	case "sender":
		return normalizeSenderValue(raw)
	case "sender_domain":
		return normalizeSenderDomainValue(raw)
	case "resource_origin":
		return normalizeOriginValue(raw)
	default:
		return "", errors.New("unsupported exception type")
	}
}

func normalizeSenderValue(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("sender address is required")
	}
	if s != raw {
		return "", errors.New("sender must be a bare email address")
	}
	if strings.ContainsAny(s, "<>,;\"()[]\\") || strings.IndexFunc(s, unicode.IsSpace) >= 0 {
		return "", errors.New("sender must be a bare email address without display name")
	}
	if strings.Count(s, "@") != 1 {
		return "", errors.New("sender must be a bare email address")
	}
	norm, err := domain.NormalizeEmail(s)
	if err != nil {
		return "", errors.New("sender must be a valid email address")
	}
	if strings.ContainsAny(norm, "<> \t\r\n") || strings.Count(norm, "@") != 1 {
		return "", errors.New("sender must be a bare email address")
	}
	return norm, nil
}

func normalizeSenderDomainValue(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s != raw {
		return "", errors.New("sender domain must be a bare domain")
	}
	if strings.ContainsAny(s, "/@:\\") {
		return "", errors.New("sender domain must be a bare domain")
	}
	norm, err := domain.NormalizeDomain(s)
	if err != nil {
		return "", errors.New("sender domain is invalid")
	}
	if domain.IsPublicSuffix(norm) {
		return "", errors.New("public suffixes are not allowed as sender domain rules")
	}
	return norm, nil
}

func normalizeOriginValue(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s != raw {
		return "", errors.New("resource origin is required")
	}
	if strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", errors.New("resource origin is invalid")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", errors.New("resource origin is invalid")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", errors.New("resource origin must use https")
	}
	if u.Opaque != "" || u.User != nil {
		return "", errors.New("resource origin is invalid")
	}
	if u.Path != "" && u.Path != "/" {
		return "", errors.New("resource origin must not include a path")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return "", errors.New("resource origin must not include a query or fragment")
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", errors.New("resource origin has an invalid port")
	}
	host := u.Hostname()
	if host == "" {
		return "", errors.New("resource origin is invalid")
	}
	var formattedHost string
	if strings.Contains(host, ":") {
		// IPv6 literal.
		if !isValidIPv6(host) {
			return "", errors.New("resource origin is invalid")
		}
		formattedHost = "[" + strings.ToLower(host) + "]"
	} else {
		normHost, err := domain.NormalizeDomain(host)
		if err != nil {
			return "", errors.New("resource origin host is invalid")
		}
		formattedHost = normHost
	}
	port := u.Port()
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", errors.New("resource origin has an invalid port")
		}
		if p == 443 {
			port = ""
		} else {
			port = strconv.Itoa(p)
		}
	}
	if port == "" {
		return "https://" + formattedHost, nil
	}
	return "https://" + formattedHost + ":" + port, nil
}

func isValidIPv6(host string) bool {
	for _, r := range host {
		if !strings.ContainsRune("0123456789abcdefABCDEF:.", r) {
			return false
		}
	}
	return strings.Count(host, ":") >= 2
}

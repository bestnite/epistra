package auth

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"mail/internal/bootstrap"
	"mail/internal/domain"
)

const ()

func validatePassword(field, password string) error {
	if strings.TrimSpace(password) == "" {
		return domain.WrapField(field, "password must not be blank")
	}
	n := utf8.RuneCountInString(password)
	if n < minPasswordLength {
		return domain.WrapField(field, fmt.Sprintf("password must be at least %d characters", minPasswordLength))
	}
	if n > maxPasswordLength {
		return domain.WrapField(field, fmt.Sprintf("password must be at most %d characters", maxPasswordLength))
	}
	return nil
}

func validateHostValue(host string, allowEmpty bool) error {
	if host == "" {
		if allowEmpty {
			return nil
		}
		return errors.New("host is required")
	}
	if len(host) > 253 || !utf8.ValidString(host) {
		return errors.New("host is invalid")
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	if strings.HasSuffix(host, ".") {
		return errors.New("host must be an IP address or hostname")
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return errors.New("host must be an IP address or hostname")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("host must be an IP address or hostname")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			switch {
			case c >= 'a' && c <= 'z':
			case c >= 'A' && c <= 'Z':
			case c >= '0' && c <= '9':
			case c == '-':
			default:
				return errors.New("host must be an IP address or hostname")
			}
		}
	}
	return nil
}

func validateListenerConfig(l bootstrap.ListenerConfig) error {
	var fields []domain.FieldError
	if err := validateHostValue(l.Host, true); err != nil {
		fields = append(fields, domain.FieldError{Field: "listener.host", Message: err.Error()})
	}
	if l.Port < 1 || l.Port > 65535 {
		fields = append(fields, domain.FieldError{Field: "listener.port", Message: "port must be between 1 and 65535"})
	}
	if len(fields) > 0 {
		return &domain.ValidationError{Fields: fields}
	}
	return nil
}

func containsControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func containsSpaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func validatePublicBaseURL(raw string) error {
	if raw == "" {
		return domain.WrapField("publicBaseUrl", "public base URL is required")
	}
	if !utf8.ValidString(raw) || containsSpaceOrControl(raw) {
		return domain.WrapField("publicBaseUrl", "public base URL must not contain whitespace or control characters")
	}
	if strings.ContainsAny(raw, "?#") {
		return domain.WrapField("publicBaseUrl", "public base URL must not contain a query or fragment")
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Opaque != "" {
		return domain.WrapField("publicBaseUrl", "public base URL is not a valid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return domain.WrapField("publicBaseUrl", "public base URL must use http or https")
	}
	if u.User != nil {
		return domain.WrapField("publicBaseUrl", "public base URL must not contain user information")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return domain.WrapField("publicBaseUrl", "public base URL must not contain a query or fragment")
	}
	if u.Host == "" {
		return domain.WrapField("publicBaseUrl", "public base URL must include a host")
	}
	if strings.HasSuffix(u.Host, ":") {
		return domain.WrapField("publicBaseUrl", "public base URL has an invalid port")
	}
	host := u.Hostname()
	if host == "" || validateHostValue(host, false) != nil {
		return domain.WrapField("publicBaseUrl", "public base URL has an invalid host")
	}
	if port := u.Port(); port != "" {
		for i := 0; i < len(port); i++ {
			if port[i] < '0' || port[i] > '9' {
				return domain.WrapField("publicBaseUrl", "public base URL has an invalid port")
			}
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return domain.WrapField("publicBaseUrl", "public base URL has an invalid port")
		}
	}
	lowerHost := strings.ToLower(host)
	if scheme == "http" && lowerHost != "localhost" && lowerHost != "127.0.0.1" && lowerHost != "::1" {
		return domain.WrapField("publicBaseUrl", "public base URL must use https except for localhost")
	}
	return nil
}

func validateAbsoluteCleanPath(field, value string) error {
	if value == "" {
		return domain.WrapField(field, "path is required")
	}
	if !utf8.ValidString(value) || strings.ContainsRune(value, 0) || containsControl(value) {
		return domain.WrapField(field, "path must not contain NUL or control characters")
	}
	if !filepath.IsAbs(value) {
		return domain.WrapField(field, "path must be absolute")
	}
	if filepath.Clean(value) != value {
		return domain.WrapField(field, "path must be clean")
	}
	return nil
}

func validateDatabaseConfig(db bootstrap.DBConfig) (bootstrap.DBConfig, error) {
	if err := validateAbsoluteCleanPath("database.sqlitePath", db.SQLitePath); err != nil {
		return bootstrap.DBConfig{}, err
	}
	return bootstrap.DBConfig{SQLitePath: db.SQLitePath}, nil
}

package auth

import (
	"crypto/x509"
	"encoding/pem"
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

const (
	minConnectTimeoutSeconds = 1
	maxConnectTimeoutSeconds = 120
	minPoolSize              = 1
	maxPoolSize              = 64
	maxPostgresFieldLen      = 128
	maxCACertPEMBytes        = 1 << 20
)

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

func validateRequiredText(field, value string, maxLen int) error {
	if value == "" || strings.TrimSpace(value) == "" {
		return domain.WrapField(field, "value is required")
	}
	if !utf8.ValidString(value) || containsControl(value) {
		return domain.WrapField(field, "value contains invalid characters")
	}
	if value != strings.TrimSpace(value) {
		return domain.WrapField(field, "value must not have leading or trailing whitespace")
	}
	if utf8.RuneCountInString(value) > maxLen {
		return domain.WrapField(field, fmt.Sprintf("value must be at most %d characters", maxLen))
	}
	return nil
}

func validateCACertPEM(text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("CA certificate PEM is required")
	}
	if len(text) > maxCACertPEMBytes {
		return errors.New("CA certificate PEM is too large")
	}
	rest := []byte(text)
	count := 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return errors.New("CA certificate PEM must contain only CERTIFICATE blocks")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || cert == nil {
			return errors.New("CA certificate PEM is invalid")
		}
		count++
	}
	if count == 0 {
		return errors.New("CA certificate PEM is invalid")
	}
	if strings.TrimSpace(string(rest)) != "" {
		return errors.New("CA certificate PEM contains unrecognized data")
	}
	return nil
}

func validateDatabaseConfig(db bootstrap.DBConfig, dbPassword string) (bootstrap.DBConfig, string, error) {
	switch db.Engine {
	case "sqlite":
		if err := validateAbsoluteCleanPath("database.sqlitePath", db.SQLitePath); err != nil {
			return bootstrap.DBConfig{}, "", err
		}
		return bootstrap.DBConfig{Engine: "sqlite", SQLitePath: db.SQLitePath}, "", nil
	case "postgres":
		var fields []domain.FieldError
		pg := db.Postgres
		if err := validateHostValue(pg.Host, false); err != nil {
			fields = append(fields, domain.FieldError{Field: "database.postgres.host", Message: err.Error()})
		}
		if pg.Port < 1 || pg.Port > 65535 {
			fields = append(fields, domain.FieldError{Field: "database.postgres.port", Message: "port must be between 1 and 65535"})
		}
		if err := validateRequiredText("database.postgres.database", pg.Database, maxPostgresFieldLen); err != nil {
			fields = appendValidationField(fields, err, "database.postgres.database")
		}
		if err := validateRequiredText("database.postgres.user", pg.User, maxPostgresFieldLen); err != nil {
			fields = appendValidationField(fields, err, "database.postgres.user")
		}
		if pg.SSLMode != "verify-ca" && pg.SSLMode != "verify-full" {
			fields = append(fields, domain.FieldError{Field: "database.postgres.sslMode", Message: "sslMode must be verify-ca or verify-full"})
		}
		if err := validateCACertPEM(pg.CACertPEM); err != nil {
			fields = append(fields, domain.FieldError{Field: "database.postgres.caCertPem", Message: err.Error()})
		}
		if pg.ConnectTimeoutSeconds < minConnectTimeoutSeconds || pg.ConnectTimeoutSeconds > maxConnectTimeoutSeconds {
			fields = append(fields, domain.FieldError{
				Field:   "database.postgres.connectTimeoutSeconds",
				Message: fmt.Sprintf("connectTimeoutSeconds must be between %d and %d", minConnectTimeoutSeconds, maxConnectTimeoutSeconds),
			})
		}
		if pg.PoolSize < minPoolSize || pg.PoolSize > maxPoolSize {
			fields = append(fields, domain.FieldError{
				Field:   "database.postgres.poolSize",
				Message: fmt.Sprintf("poolSize must be between %d and %d", minPoolSize, maxPoolSize),
			})
		}
		if len(fields) > 0 {
			return bootstrap.DBConfig{}, "", &domain.ValidationError{Fields: fields}
		}
		normalized := bootstrap.DBConfig{
			Engine: "postgres",
			Postgres: bootstrap.PostgresConfig{
				Host:                  pg.Host,
				Port:                  pg.Port,
				Database:              pg.Database,
				User:                  pg.User,
				PasswordCipher:        "",
				SSLMode:               pg.SSLMode,
				CACertPEM:             strings.TrimSpace(pg.CACertPEM),
				ConnectTimeoutSeconds: pg.ConnectTimeoutSeconds,
				PoolSize:              pg.PoolSize,
			},
		}
		return normalized, dbPassword, nil
	default:
		return bootstrap.DBConfig{}, "", domain.WrapField("database.engine", `engine must be "sqlite" or "postgres"`)
	}
}

func appendValidationField(fields []domain.FieldError, err error, fallbackField string) []domain.FieldError {
	var verr *domain.ValidationError
	if errors.As(err, &verr) {
		return append(fields, verr.Fields...)
	}
	return append(fields, domain.FieldError{Field: fallbackField, Message: err.Error()})
}

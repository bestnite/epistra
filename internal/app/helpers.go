package app

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/store"
)

const (
	maxPostgresFieldLen = 128
	maxCAFileBytes      = 1 << 20
)

func validateAbsoluteCleanPath(path string) error {
	if path == "" {
		return errors.New("path is required")
	}
	if !utf8.ValidString(path) || strings.ContainsRune(path, 0) || containsControl(path) {
		return errors.New("path must not contain NUL or control characters")
	}
	if !filepath.IsAbs(path) {
		return errors.New("path must be absolute")
	}
	if filepath.Clean(path) != path {
		return errors.New("path must be clean")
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

func validateHostText(host string, allowEmpty bool) error {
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
			case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-':
			default:
				return errors.New("host must be an IP address or hostname")
			}
		}
	}
	return nil
}

func validateRequiredTextApp(value string, maxLen int) error {
	if value == "" || strings.TrimSpace(value) == "" {
		return errors.New("value is required")
	}
	if !utf8.ValidString(value) || containsControl(value) {
		return errors.New("value contains invalid characters")
	}
	if value != strings.TrimSpace(value) {
		return errors.New("value must not have leading or trailing whitespace")
	}
	if utf8.RuneCountInString(value) > maxLen {
		return fmt.Errorf("value must be at most %d characters", maxLen)
	}
	return nil
}

func validateCACertPEM(text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("CA certificate PEM is required")
	}
	if len(text) > maxCAFileBytes {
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

// normalizePostgresRequest validates a PostgreSQL config supplied to the
// maintenance database endpoints and applies bounded defaults for omitted
// timeout/pool values.
func normalizePostgresRequest(pg bootstrap.PostgresConfig) (bootstrap.PostgresConfig, *domain.ValidationError) {
	var fields []domain.FieldError
	if err := validateHostText(pg.Host, false); err != nil {
		fields = append(fields, domain.FieldError{Field: "postgres.host", Message: err.Error()})
	}
	if pg.Port < 1 || pg.Port > 65535 {
		fields = append(fields, domain.FieldError{Field: "postgres.port", Message: "port must be between 1 and 65535"})
	}
	if err := validateRequiredTextApp(pg.Database, maxPostgresFieldLen); err != nil {
		fields = append(fields, domain.FieldError{Field: "postgres.database", Message: err.Error()})
	}
	if err := validateRequiredTextApp(pg.User, maxPostgresFieldLen); err != nil {
		fields = append(fields, domain.FieldError{Field: "postgres.user", Message: err.Error()})
	}
	if pg.SSLMode != "verify-ca" && pg.SSLMode != "verify-full" {
		fields = append(fields, domain.FieldError{Field: "postgres.sslMode", Message: "sslMode must be verify-ca or verify-full"})
	}
	ca := strings.TrimSpace(pg.CACertPEM)
	if err := validateCACertPEM(ca); err != nil {
		fields = append(fields, domain.FieldError{Field: "postgres.caCertPem", Message: err.Error()})
	}
	timeout := pg.ConnectTimeoutSeconds
	if timeout == 0 {
		timeout = 10
	}
	if timeout < 1 || timeout > 120 {
		fields = append(fields, domain.FieldError{Field: "postgres.connectTimeoutSeconds", Message: "connectTimeoutSeconds must be between 1 and 120"})
	}
	pool := pg.PoolSize
	if pool == 0 {
		pool = 4
	}
	if pool < 1 || pool > 64 {
		fields = append(fields, domain.FieldError{Field: "postgres.poolSize", Message: "poolSize must be between 1 and 64"})
	}
	if len(fields) > 0 {
		return bootstrap.PostgresConfig{}, &domain.ValidationError{Fields: fields}
	}
	return bootstrap.PostgresConfig{
		Host:                  pg.Host,
		Port:                  pg.Port,
		Database:              pg.Database,
		User:                  pg.User,
		SSLMode:               pg.SSLMode,
		CACertPEM:             ca,
		ConnectTimeoutSeconds: timeout,
		PoolSize:              pool,
	}, nil
}

func samePostgresTarget(a, b bootstrap.PostgresConfig) bool {
	return strings.EqualFold(a.Host, b.Host) &&
		a.Port == b.Port &&
		a.Database == b.Database &&
		a.User == b.User &&
		a.SSLMode == b.SSLMode &&
		strings.TrimSpace(a.CACertPEM) == strings.TrimSpace(b.CACertPEM)
}

func writeTempCA(pemText string) (string, func(), error) {
	if strings.TrimSpace(pemText) == "" {
		return "", nil, errors.New("empty CA certificate")
	}
	f, err := os.CreateTemp("", "mail-pg-ca-*.pem")
	if err != nil {
		return "", nil, err
	}
	name := f.Name()
	cleanup := func() { _ = os.Remove(name) }
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, err
	}
	if _, err := f.WriteString(pemText); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return name, cleanup, nil
}

func buildPostgresDSN(pg bootstrap.PostgresConfig, password, caPath string) string {
	u := &url.URL{
		Scheme: "postgres",
		Host:   net.JoinHostPort(pg.Host, strconv.Itoa(pg.Port)),
		Path:   "/" + pg.Database,
	}
	u.User = url.UserPassword(pg.User, password)
	q := u.Query()
	if pg.SSLMode != "" {
		q.Set("sslmode", pg.SSLMode)
	}
	if caPath != "" {
		q.Set("sslrootcert", caPath)
	}
	if pg.ConnectTimeoutSeconds > 0 {
		q.Set("connect_timeout", strconv.Itoa(pg.ConnectTimeoutSeconds))
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// managedStore closes the underlying store and then removes any temporary CA
// file that must remain readable for new pooled connections.
type managedStore struct {
	domain.Store
	once    sync.Once
	cleanup func()
}

func (m *managedStore) Close() error {
	err := m.Store.Close()
	m.once.Do(func() {
		if m.cleanup != nil {
			m.cleanup()
		}
	})
	return err
}

func openPostgresStore(ctx context.Context, pg bootstrap.PostgresConfig, password string, maxConns int) (domain.Store, error) {
	caPath, cleanup, err := writeTempCA(pg.CACertPEM)
	if err != nil {
		return nil, err
	}
	timeout := pg.ConnectTimeoutSeconds
	if timeout <= 0 {
		timeout = 10
	}
	openCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout+15)*time.Second)
	defer cancel()
	dsn := buildPostgresDSN(pg, password, caPath)
	st, err := store.OpenPostgres(openCtx, dsn, maxConns)
	if err != nil {
		cleanup()
		return nil, err
	}
	return &managedStore{Store: st, cleanup: cleanup}, nil
}

func (r *Runtime) cipherFromBootstrap() (*crypto.Cipher, error) {
	key, err := r.bs.MasterKey()
	if err != nil {
		return nil, err
	}
	return crypto.NewCipher(key)
}

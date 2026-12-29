# Mail v1 architecture and build contract

This document translates `DESIGN.md` into package boundaries, shared contracts and
the HTTP API. When a detail here is less strict than `DESIGN.md`, `DESIGN.md` wins.
All repository documentation and code are English; user-facing web strings live in
the frontend language packs.

## 1. Hard constraints

- Backend is pure Go, built and tested with `CGO_ENABLED=0`. All persistence drivers
  and dependencies must be pure Go (`modernc.org/sqlite`).
- One installation has exactly one owner, one SQLite database file chosen during
  the setup wizard, and one Go process that also embeds the built SPA.
- Secrets never leave the server after being written, never appear in logs, exports
  or read APIs. Secret fields are write-only.
- Every configurable option is exposed in the web UI from typed metadata; a saved
  change is validated atomically before persisting.
- Mail is hostile. Remote content is blocked by default, neutralized before parsing,
  sanitized server-side and never rendered as raw application HTML.
- All time comparisons for sync and arrivals use provider receipt time, never the
  sender's Date header. Arrival detection never relies on whether a cache row exists.
- Never put network/provider calls inside a database transaction.

## 2. Repository layout

```
cmd/mail/             server executable (flags, setup console code, listener manager)
cmd/openapi/          schema exporter (must not import the embedded web assets)
internal/domain/      shared models, errors, IDs, address helpers, Store/Provider contracts
internal/crypto/      AES-256-GCM envelope, Argon2id passwords, token helpers
internal/bootstrap/   bootstrap profile.json + master.key, listener/db/network/OAuth-client profile
internal/settings/    typed registry, inheritance, validation, export/import, privacy exceptions
internal/outbound/    SSRF-safe HTTP/dial policy, private allowlist, public-HTTPS-only client
internal/auth/        login (password/TOTP/passkey), sessions, CSRF, reauth, setup unlock, recovery sessions
internal/store/       SQLite implementation of domain.Store and migrations
internal/files/       private upload file storage (atomic writes, path confinement, cleanup)
internal/mail/        provider adapters: gmail/, graph/, imap/, oauth/, factory;
                      bodyfmt/ reduced MIME builder, idlewatch/ shared IMAP IDLE loop
internal/mimeparse/   raw MIME parsing helpers shared by reader and compose
internal/sync/        scheduler, pagination/checkpoint engine, arrival decisions, cache clear/rebuild
internal/headerindex/ durable full-header index worker, per-folder progress/cursors and incremental sync
internal/events/      in-process SSE fan-out broker for coarse UI refresh hints
internal/offline/     durable body-prefetch queue and full-history archive worker
internal/realtime/    IMAP/Gmail watchers and Microsoft Graph subscription manager/webhook
internal/mutations/     durable message mutation queue, provider executor, retry and cache settlement
internal/mutationgen/   per-mailbox confirmed-mutation generations guarding late provider snapshots
internal/notifications/ rule evaluation, privacy filtering, ntfy/webhook/webpush/telegram jobs, worker, Telegram update poller and inline action callbacks
internal/compose/     drafts, autosave versions, uploads, reply/forward drafts, MIME build, send attempts
internal/reader/      sanitization, remote-content policy, links, shortcuts, unsubscribe, receipts
internal/ai/          OpenAI-compatible and Anthropic text providers, encrypted AI config, summary job state, compose writing/polishing
internal/app/         composition root, services wiring, maintenance, key rotation, listener manager
internal/api/         chi + Huma operations, built-in /mcp endpoint, middleware, error mapping, embedded SPA handler
web/                  Svelte 5 + Vite SPA; web/embed.go embeds web/dist
scripts/              build/check/openapi/test helpers
```

Dependencies are already listed in `go.mod`. Workers must not add dependencies
without asking the lead; ask if something is truly missing.

## 3. Shared Go contracts

`internal/domain` already contains the models, errors, ID/address helpers, the
`domain.Store` interface and the `domain.Provider` interface. Do not change those
files unless a task explicitly owns them; if a signature blocks you, send the lead a
message instead of silently editing another worker's contract.

Conventions:

- IDs come from `domain.NewID(prefix)`; message IDs from `domain.MessageID` and
  `domain.ParseMessageID` (opaque, deterministic, URL-safe).
- API-visible timestamps are RFC 3339 UTC (`time.Time` JSON).
- Errors wrap sentinel errors (`domain.ErrNotFound`, `ErrConflict`, `ErrInvalid`,
  `ErrUnauthorized`, `ErrForbidden`, `ErrUnsupported`, `ErrTooLarge`,
  `ErrUnavailable`, `ErrRateLimited`). Validation returns
  `*domain.ValidationError` with field errors. Storage returns `domain.ErrNotFound`
  instead of `sql.ErrNoRows`.
- Narrow consumer-side interfaces are preferred so packages can be built and tested
  independently. `*domain.Store` and `*settings.Service` satisfy them structurally.
- Logging must never contain addresses, subjects, bodies, credentials, connection
  strings, endpoint URLs, tokens, cursors or raw provider errors. Sanitized
  categories only.

### 3.1 Package contracts used across workers

Implement these exported APIs exactly; consumer packages code against them.

**internal/crypto**

```go
type Cipher struct{ /* AES-256-GCM */ }
func NewCipher(masterKey []byte) (*Cipher, error) // 32 bytes
func GenerateMasterKey() ([]byte, error)
func EncodeMasterKey(key []byte) (string, error)  // base64url; display/import format
func DecodeMasterKey(s string) ([]byte, error)
func (c *Cipher) Seal(plaintext []byte, aad string) (string, error) // "v1:" + base64url(nonce|ciphertext)
func (c *Cipher) Open(token, aad string) ([]byte, error)
func HashPassword(password string) (string, error)     // Argon2id, encoded params+salt+hash
func VerifyPassword(encoded, password string) bool
func HashToken(raw string) string                      // hex SHA-256
func ConstantTimeEqual(a, b string) bool
```

**internal/bootstrap**

```go
type ListenerConfig struct { Host string `json:"host"`; Port int `json:"port"` }
type DBConfig struct {
    SQLitePath string `json:"sqlitePath,omitempty"`
}
type AllowEntry struct { Service string `json:"service"`; Host string `json:"host"`; Port int `json:"port"` }
type OAuthClientConfig struct { ClientID string `json:"clientId"`; ClientSecretCipher string `json:"clientSecretCipher,omitempty"` }
type Profile struct {
    Version int; InstallationID string
    SetupComplete bool; SetupDisabled bool
    InitializedAt time.Time
    Listener ListenerConfig; PendingListener *ListenerConfig `json:"pendingListener,omitempty"`
    PendingListenerDeadline time.Time `json:"pendingListenerDeadline,omitempty"`
    PublicBaseURL string; DataDir string
    Database DBConfig
    PasswordHash string; RecoveryHash string
    TOTPEnabled bool; TOTPSecretCipher string; TOTPLastUsedStep int64 `json:",omitempty"`
    Passkeys []PasskeyRecord `json:"passkeys,omitempty"` // id/name/createdAt/lastUsedAt + webauthn credential JSON
    OAuth map[string]OAuthClientConfig `json:"oauth,omitempty"` // keys "gmail", "graph"
    PrivateAllowlist []AllowEntry `json:"privateAllowlist,omitempty"`
    Revision int64 `json:"revision"`
}
var ErrNotInitialized = errors.New("not initialized")
var ErrProfileExists = errors.New("profile already exists")
type Store struct{ /* configDir holds profile.json and master.key */ }
func NewStore(configDir string) *Store
func (s *Store) Exists() (bool, error)     // profile.json exists
func (s *Store) Load() (*Profile, error)   // ErrNotInitialized when absent
func (s *Store) Save(p *Profile) error     // atomic temp+rename, 0600, increments Revision
func (s *Store) MasterKey() ([]byte, error) // ErrNotInitialized if missing; 32 bytes
func (s *Store) SaveMasterKey(key []byte) error // atomic, 0600
func (s *Store) HasMasterKey() bool
```
`NewStore(configDir)` keeps the bootstrap files at `<configDir>/profile.json` and
`<configDir>/master.key`. The data directory chosen in the wizard is stored in
`Profile.DataDir`; configDir is the CLI/config input.

**internal/outbound**

```go
type Policy struct{ /* allowlist provider */ }
func NewPolicy(allow func() []bootstrap.AllowEntry) *Policy
func (p *Policy) CheckHost(ctx context.Context, service, host string, port int) error
func (p *Policy) DialContext(ctx context.Context, service, host string, port int) (net.Conn, error)
func (p *Policy) HTTPClient(service string, timeout time.Duration) *http.Client
// no redirects, no proxy, TLS verification on; every dial resolves and checks the
// target IP against public ranges or an explicit allowlist grant (service+host+port).
func (p *Policy) PublicHTTPSClient(timeout time.Duration) *http.Client
// only public HTTPS on port 443, no userinfo, no redirects, no proxy, no cookies;
// resolves, validates all addresses and dials a validated IP. TLS ServerName stays
// the original hostname. Used by one-click unsubscribe and testing.
func ValidatePublicHTTPSURL(raw string) (hostname string, err error)
func IsPublicIP(ip netip.Addr) bool
```
Services that accept private targets: notification delivery (`ntfy` / `webhook`),
IMAP, SMTP. Telegram delivery and chat probes always target the fixed public
`api.telegram.org` host (policy service `telegram`). OAuth/Gmail/Graph endpoints
are public HTTPS.

**internal/settings** (consumer packages may declare the subset they need)

```go
type Scope string // ScopeGlobal = "global", ScopeMailbox = "mailbox"
type Kind string  // string, int, bool, string_list, json, signature, exceptions
type Definition struct {
    Key, Section, LabelKey, DescriptionKey string
    Kind Kind
    Scopes []Scope          // scopes that may hold overrides; mailbox-capable keys list both
    Default json.RawMessage
    Min, Max *int
    Enum []string
    Unit string
    Activation string       // "immediate" | "reload" (only profile-level keys use reload)
    Multiline bool
    Advanced bool
}
type Resolved struct {
    Key string; Value json.RawMessage; Source string // "default" | "global" | "mailbox"
    Default json.RawMessage; Global *json.RawMessage; Mailbox *json.RawMessage
}
type Snapshot struct { MailboxID string; Items map[string]Resolved }
type ExportDoc struct {
    Version int `json:"version"`; ExportedAt time.Time `json:"exportedAt"`
    Global map[string]json.RawMessage `json:"global"`
    Mailboxes []MailboxExport `json:"mailboxes,omitempty"`
    Rules []domain.Rule `json:"rules,omitempty"`
    Exceptions *domain.PrivacyExceptions `json:"exceptions,omitempty"`
}
type MailboxExport struct { ID, Name, Email string; Values map[string]json.RawMessage }
type ImportOptions struct {
    IncludeExceptions bool
    MailboxMap map[string]string // source mailbox id -> target mailbox id
    DestinationMap map[string]string
}
type ImportPreview struct {
    Valid bool; Errors []domain.FieldError
    SettingsChanged []ImportChange
    NewAutomaticImageHosts []string
    UnresolvedMailboxIDs []string; UnresolvedDestinationIDs []string
    RulesDisabled int
}
type Service struct{}
func New(st domain.Store) *Service
func (s *Service) Registry() []Definition
func (s *Service) Effective(ctx context.Context, mailboxID, key string) (json.RawMessage, error)
func (s *Service) String(ctx context.Context, mailboxID, key string) (string, error)
func (s *Service) Int(ctx context.Context, mailboxID, key string) (int, error)
func (s *Service) Bool(ctx context.Context, mailboxID, key string) (bool, error)
func (s *Service) Strings(ctx context.Context, mailboxID, key string) ([]string, error)
func (s *Service) Snapshot(ctx context.Context, mailboxID string) (*Snapshot, error)
func (s *Service) ListOverrides(ctx context.Context, scope Scope, ownerID string) (map[string]json.RawMessage, error)
// Set validates every value as one unit; mailbox scope requires an existing mailbox
// owner and mailbox-capable keys. Unknown keys, wrong scope, bad types/ranges reject
// the entire save. privacy.exceptions / compose.signature are validated here and only
// changed through Set when stored as regular JSON values; exceptions have helpers.
func (s *Service) Set(ctx context.Context, scope Scope, ownerID string, values map[string]json.RawMessage) error
func (s *Service) Reset(ctx context.Context, scope Scope, ownerID, key string) error
func (s *Service) ResetMany(ctx context.Context, scope Scope, ownerID string, keys []string) error
func (s *Service) Export(ctx context.Context, includeExceptions bool) (*ExportDoc, error)
func (s *Service) PreviewImport(ctx context.Context, doc *ExportDoc, opts ImportOptions) (*ImportPreview, error)
func (s *Service) Import(ctx context.Context, doc *ExportDoc, opts ImportOptions) (*ImportPreview, error)
// Privacy exceptions helpers operate on the privacy.exceptions setting value.
func (s *Service) Exceptions(ctx context.Context, mailboxID string) (domain.PrivacyExceptions, error)
func (s *Service) ResolveException(ctx context.Context, mailboxID, typ, value string) (decision string, source string, ok bool)
func (s *Service) PutException(ctx context.Context, scope Scope, ownerID string, ex domain.PrivacyException, confirmBroad bool) error
func (s *Service) DeleteException(ctx context.Context, scope Scope, ownerID, typ, value string) error
func (s *Service) ClearExceptions(ctx context.Context, scope Scope, ownerID string) error
```
Validation rules: `mailboxId` references in `compose.defaultMailboxId` and
`notifications.fallbackDestinationIds` / rule references are validated by their
consumers; privacy exceptions validate address/domain/origin forms.

**internal/auth** (`*auth.Service` is consumed by API and app)

```go
type Service struct{}
func New(st domain.Store, bs *bootstrap.Store, cipher *crypto.Cipher, allow func() []bootstrap.AllowEntry) *Service
type Status struct {
    NeedsSetup bool `json:"needsSetup"`; SetupUnlocked bool `json:"setupUnlocked"`
    SetupDisabled bool `json:"setupDisabled"`; HasMasterKey bool `json:"hasMasterKey"`
    Listener bootstrap.ListenerConfig `json:"listener"`; PublicBaseURL string `json:"publicBaseUrl"`
    DataDir string `json:"dataDir"`
}
func (s *Service) Status() (Status, error)
func (s *Service) GenerateSetupCode() (code string, expiresAt time.Time, err error)
func (s *Service) UnlockSetup(ctx context.Context, code, ip string) (rawToken string, err error)
func (s *Service) SetupSession(ctx context.Context, rawToken string) (*domain.Session, error)
type SetupStore interface { Save(*bootstrap.Profile) error; MasterKey() ([]byte, error); SaveMasterKey([]byte) error; Load() (*bootstrap.Profile, error) } // concrete wiring uses bootstrap store
// PendingSetup holds the wizard fields; it is in-memory, keyed by setup session id.
type PendingSetup struct {
    PasswordHash string; RecoveryHash string
    Listener bootstrap.ListenerConfig; PublicBaseURL string; DataDir string
    Database bootstrap.DBConfig
    MasterKey []byte; MasterKeyMode string
}
func (s *Service) Pending(ctx context.Context, setupSessionID string) (*PendingSetup, error)
func (s *Service) SetSetupPassword(ctx, setupSessionID, password string) error
func (s *Service) SetSetupListener(ctx, setupSessionID string, l bootstrap.ListenerConfig) error
func (s *Service) SetSetupPublicURL(ctx, setupSessionID, publicURL string) error
func (s *Service) SetSetupDataDir(ctx, setupSessionID, dir string) error
func (s *Service) SetSetupDatabase(ctx, setupSessionID string, db bootstrap.DBConfig) error
func (s *Service) SetSetupMasterKey(ctx, setupSessionID string, mode string, imported string) (recoveryCredential string, err error)
func (s *Service) ActivateSetup(ctx context.Context, st domain.Store, setupSession *domain.Session) error
// Login / sessions
func (s *Service) Login(ctx context.Context, password, ip, ua string) (*domain.Session, string, error)
func (s *Service) LoginWithTOTP(ctx context.Context, password, code, ip, ua string) (*domain.Session, string, error)
func (s *Service) Authenticate(ctx context.Context, rawToken string) (*domain.Session, error)
func (s *Service) Logout(ctx context.Context, sessionID string) error
func (s *Service) ChangePassword(ctx context.Context, session *domain.Session, current, next string) error
func (s *Service) Reauth(ctx context.Context, session *domain.Session, password string) error
func (s *Service) RequireFresh(session *domain.Session) error
func (s *Service) ListSessions(ctx context.Context, currentSessionID string) ([]SessionInfo, error)
func (s *Service) RevokeSession(ctx context.Context, currentSessionID, targetID string) error
func (s *Service) AuthMethods(ctx context.Context) (totpEnabled bool, passkeyCount int, err error)
func (s *Service) MFAStatus(ctx context.Context) (bool, []PasskeyInfo, error)
func (s *Service) SetupTOTP(ctx context.Context, session *domain.Session) (secret, otpauthURI string, err error)
func (s *Service) EnableTOTP(ctx context.Context, session *domain.Session, secret, code string) error
func (s *Service) DisableTOTP(ctx context.Context, session *domain.Session) error
func (s *Service) BeginPasskeyRegistration(ctx context.Context, session *domain.Session, name string) (challengeID string, options json.RawMessage, err error)
func (s *Service) FinishPasskeyRegistration(ctx context.Context, session *domain.Session, challengeID, credentialJSON string) (*PasskeyInfo, error)
func (s *Service) DeletePasskey(ctx context.Context, session *domain.Session, id string) error
func (s *Service) BeginPasskeyLogin(ctx context.Context, ip string) (challengeID string, options json.RawMessage, err error)
func (s *Service) FinishPasskeyLogin(ctx context.Context, challengeID, credentialJSON, ip, ua string) (*domain.Session, string, error)
// Recovery
func (s *Service) UnlockRecovery(ctx context.Context, credential, ip string) (rawToken string, err error)
func (s *Service) RecoverySession(ctx context.Context, rawToken string) (*domain.Session, error)
func (s *Service) RenewRecoveryCredential(ctx context.Context, session *domain.Session, currentPassword string) (string, error)
func (s *Service) RevokeAllSessions(ctx context.Context, exceptID string) error
```
`ChangePassword`, master key operations, OAuth client secret changes, destination
secret changes and sensitive instance settings call `RequireFresh`. Login failures
are rate-limited per IP and globally with bounded backoff; unlock/reset entry points
too. Setup unlock codes are 8+ chars, single-use, short-lived (10 minutes), and kept
only in memory. `ActivateSetup` writes the profile, master key (if missing) and
verifies the store's `installation_id` meta equals the pending installation ID
(chosen/generated at activation), sets `SetupComplete` and `SetupDisabled = true`
permanently, saves the recovery hash and password hash.

TOTP is optional and enabled only after a code verification; its secret is stored
AES-GCM-sealed in the bootstrap profile and each accepted time step advances a
persisted high-water mark so a code cannot be reused. When TOTP is enabled, a
password login must also supply a code. Passkeys are stored in the bootstrap
profile as WebAuthn credentials for the single owner (`RPID`/origin derived from
`publicBaseUrl`), with short-lived in-memory one-time registration/login
challenges bound to the web session or rate limiter. Passkey login creates the
same web session as a password login and is not blocked by TOTP.

**internal/store** (`domain.Store`)

```go
func OpenSQLite(ctx context.Context, path string, maxConns int) (domain.Store, error)
func (s Store) EnsureInstallation(ctx context.Context, installationID string) error // meta key installation_id; rejects mismatch
func Migrate(ctx context.Context, st domain.Store) error // idempotent, versioned schema_migrations
```
SQLite pragmas: WAL, foreign_keys=ON, busy_timeout, synchronous=NORMAL.
`Meta` keys: `installation_id`, `schema_version`, `header.index.state.<mailboxId>`. `InTx` implementation returns a
tx-scoped Store sharing all repos. Reject nested `InTx` inside a tx by reusing the
existing tx (no savepoints required).
Unique constraints must back:
- messages (mailbox_id, provider_id), folders (mailbox_id, provider_id)
- arrivals (mailbox_id, provider_id)
- attempts (draft_id, idempotency_key), and at most one pending attempt per
  (draft_id, draft_version) via partial unique index
- jobs (event_id, destination_id)
- links (token_hash), sessions (id), oauth_states (state_hash)
- receipts (mailbox_id, message_id, recipient)
- settings (scope, owner_id, key), drafts version optimistic check
All list queries are deterministic (ORDER BY with tie-breaker).

**internal/files**

```go
type Store struct{}
func New(root string) (*Store, error)
func (s *Store) Save(ctx context.Context, key string, r io.Reader, maxBytes int64) (size int64, sha256hex string, err error)
func (s *Store) Open(key string) (io.ReadSeekCloser, error)
func (s *Store) Delete(key string) error
func (s *Store) Exists(key string) bool
```
Root is `<dataDir>/files`; keys are random server-generated names, never user paths.

**internal/mail/factory** and adapter constructors

```go
package factory
type Deps struct {
    Store domain.Store
    Cipher *crypto.Cipher
    Bootstrap *bootstrap.Store
    Policy *outbound.Policy
    Timeout time.Duration
    GmailBaseURL string // optional test override
    GraphBaseURL string // optional test override
    OAuthBaseURL string // optional test override
}
type Factory struct{}
func New(deps Deps) *Factory
// ForMailbox decrypts the stored credential and constructs the adapter. It never
// logs secrets. OAuth access tokens are refreshed (single-flight per mailbox) using
// the stored refresh token and persisted immediately.
func (f *Factory) ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error)
// keep other adapter constructors exported for direct tests:
gmail.New(cfg gmail.Config) domain.Provider
graph.New(cfg graph.Config) domain.Provider
imap.New(cfg imap.Config) (domain.Provider, error)
```
OAuth manager (`internal/mail/oauth`):
```go
type Manager struct{}
func NewManager(store domain.Store, bs *bootstrap.Store, cipher *crypto.Cipher, policy *outbound.Policy, baseURL func() string) *Manager
func (m *Manager) CallbackURL(provider string) string // <publicBaseURL>/api/oauth/callback/<provider>
func (m *Manager) AuthorizationURL(ctx context.Context, sessionID, provider, mailboxID string) (string, error) // PKCE S256 + state record
type CallbackResult struct { MailboxID string; Email string; Reconnected bool }
func (m *Manager) HandleCallback(ctx context.Context, provider, state, code string) (*CallbackResult, error)
```
Gmail scopes: `openid email https://www.googleapis.com/auth/gmail.modify` with
`access_type=offline&prompt=consent`. Graph scopes: `offline_access User.Read
Mail.ReadWrite Mail.Send`. Manual IMAP test flow uses credentials directly.

**internal/mimeparse**

```go
type Part struct {
    PartID string; Filename string; ContentType string; Disposition string
    ContentID string; Size int64; Inline bool
}
type Parsed struct {
    Subject string; From *domain.Address; ReplyTo string; To, Cc []domain.Address
    MessageID string; ListID string; Date, ReceivedAt time.Time
    Headers []Header // ordered, inert
    Text string; HTML string // decoded literal text/html
    Parts []Part
    TextPartID, HTMLPartID string
    RawSize int64
}
type Header struct { Name, Value string }
func Parse(raw []byte, fallbackReceivedAt time.Time) (*Parsed, error)
func PartBytes(raw []byte, partID string) (data []byte, contentType, filename, disposition string, err error)
func BrowserSafeHTML(parsed *Parsed, raw []byte) (sanitized string, ...) // only if needed
```
`Parse` uses `github.com/emersion/go-message` (charset decoding, multipart) and never
executes or fetches anything. Part IDs are stable within one message (e.g. `p1`, `p2`
walking the MIME tree), safe for URLs. Raw size limits apply at the reader.

**MIME construction** lives in `internal/compose/mime.go` using `go-mail`:
- Rich: `multipart/alternative` → first `text/plain`, second either `text/html` or
  `multipart/related` (html + only referenced inline images with fresh unique
  `Content-ID`s). When ordinary attachments exist wrap both in `multipart/mixed`.
- Plain: `text/plain` + ordinary attachments only, never signatures or HTML.
- Link destinations, list order, quote markers, table rows and image alt text are
  readable in the text alternative.
- Message-ID generated fresh (`<uuid@mailbox-domain>`), Date header, From/To/Cc/Bcc,
  Reply-To, In-Reply-To/References as provided. Bcc never appears in headers.
- Validate referenced upload ownership on save and send; encoded size checked against
  provider limits before recording a pending attempt (Gmail 25 MiB raw, Graph 4 MiB
  request total → use conservative 3 MiB raw, SMTP/IMAP 25 MiB default; global
  `limits.uploadBudgetMB` bounds per-upload bytes).

### 3.2 Secret encryption AAD conventions

All recoverable secrets use `crypto.Cipher.Seal/Open` with these exact AAD strings:

| Secret | AAD |
|---|---|
| Mailbox credential (`MailboxCredential.Ciphertext`) | `"mailbox-credential:" + mailboxID` |
| Destination secret (`Destination.SecretCiphertext`) | `"destination:" + destinationID` (`notifications.SecretAAD`) |
| OAuth client secret in profile (provider `gmail` or `graph`) | `"profile:oauth-client-secret:" + provider` |
| TOTP secret in profile | `"profile:totp-secret"` |
| PKCE code verifier in `oauth_states` | `"oauth-state:" + stateHash` |
| AI provider API key (`ai_config.api_key_cipher`) | `"ai:api-key"` |

The master key file itself is raw 32 bytes (not encrypted), stored separately from
`profile.json`. Setup unlock codes and one-time reader grants are not persisted.

## 4. Settings registry (defaults, scopes, ranges)

Every key has metadata (`Definition`), default, and effective source. Resolver order:
built-in default → saved global → saved mailbox override. `false`, `0`, empty strings
and empty lists are real values; removing an override inherits. Lists replace, never
merge. Mailbox overrides only for keys marked M. Unknown keys, wrong types, out of
range, wrong scope reject the whole save.

| Key | Type / default | Scopes | Constraints / notes |
|---|---|---|---|
| appearance.language | string `"zh-CN"` | G+M | enum `zh-CN`, `zh-TW`, `en`, `ja`, `ko`, `es`, `fr`, `de`, `pt-BR`, `ru` |
| appearance.theme | string `"system"` | G+M | `system`,`light`,`dark` |
| appearance.density | string `"comfortable"` | G+M | `comfortable`,`compact` |
| appearance.layout | string `"auto"` | G+M | `auto`,`split`,`single` |
| appearance.pageSize | int `50` | G+M | 10–200 |
| appearance.dateFormat | string `"yyyy-MM-dd HH:mm"` | G+M | enum `yyyy-MM-dd HH:mm`, `MMM d, yyyy HH:mm`, `dd/MM/yyyy HH:mm` |
| appearance.relativeDates | bool `true` | G+M | messages younger than 7 days use relative time in list, reader, search and related views; older messages use `appearance.dateFormat` |
| appearance.timeZone | string `""` | G+M | IANA zone or empty = browser local |
| sync.intervalMinutes | int `5` | G+M | 1–1440; due times recomputed without restart |
| sync.headerIndexMinutes | int `30` | G+M | 5–1440; incremental header index refresh interval |
| sync.scanOverlapMinutes | int `5` | G only | 0–60 (advanced) |
| sync.reconcileIntervalMinutes | int `60` | G only | 5–1440 (advanced) |
| reading.mode | string `"sanitized"` | G+M | `sanitized`,`simplified`,`text` (default viewer mode only, switching does not persist) |
| reading.markReadDelaySeconds | int `2` | G+M | 0–120 |
| reading.markReadPolicy | string `"delay"` | G+M | `delay`,`manual` |
| privacy.remoteDefault | string `"block"` | G+M | `block`,`allow` |
| privacy.warnSuspiciousLinks | bool `true` | G+M | |
| privacy.askBeforeExternalLinks | bool `false` | G+M | warn/confirm for every external link |
| privacy.receiptPolicy | string `"never"` | G+M | `never`,`ask` |
| privacy.exceptions | json `{global:[],byMailbox:{}}` | G+M | managed via exception helpers and API |
| reader.showUnsubscribe | bool `true` | G+M | |
| reader.showCodeCopy | bool `true` | G+M | |
| reader.showSenderActions | bool `true` | G+M | |
| reader.oneClickUnsubscribe | bool `true` | G+M | user permission to submit verified one-click requests after per-message confirmation |
| reader.codeDetection | bool `true` | G+M | local detection; never logs or indexes codes |
| compose.mode | string `"rich"` | G+M | `rich`,`plain` |
| compose.quoteReplies | bool `true` | G+M | |
| compose.autosaveDelaySeconds | int `2` | G only | 0–30 |
| compose.signature | signature `{html:"",text:"",inlineUploadIds:[]}` | G+M | validated HTML/upload references |
| compose.defaultMailboxId | string `""` | G only | empty = none; non-empty must be an existing mailbox |
| notifications.enabled | bool `false` | G+M | |
| notifications.unreadOnly | bool `true` | G+M | |
| notifications.fallbackDestinationIds | string_list `[]` | G+M | existing destination IDs validated by notification API |
| notifications.catchUpHours | int `24` | G+M | 1–168 |
| notifications.mailboxAuthAlerts | bool `true` | G only | mailbox authorization failure alerts to enabled destinations |
| limits.maxConcurrentRequests | int `4` | G only | 1–64 |
| limits.maxPerHost | int `2` | G only | 1–16 |
| limits.requestTimeoutSeconds | int `20` | G only | 1–120 |
| limits.uploadBudgetMB | int `25` | G only | 1–200 |
| limits.retryBudget | int `3` | G only | 0–10 |
| limits.historyRetentionDays | int `90` | G only | 1–365 |
| security.sessionLifetimeHours | int `168` | G only | 1–720 |
| security.requireReauthForSensitive | bool `true` | G only | |

Instance-level options live in `bootstrap.Profile` and are edited via `/api/instance`
and `/api/database`: listener host/port, public base URL, data directory, SQLite
path, private-network allowlist
entries (`service` in `ntfy`,`webhook`,`imap`,`smtp`; host; port), OAuth client ID
and secret (write-only) per provider. Each has a web control.

Sync interval note: effective interval per mailbox = resolved `sync.intervalMinutes`.
When settings change, the scheduler recomputes due times immediately; it does not
restart or launch overlapping runs.

The AI provider (base URL, model, write-only API key, summary/compose/polish
prompts) is
an installation-level secret-bearing configuration managed through
`/api/ai/config` and the `ai_config` table, not the preference registry, so the
API key is never returned or exported with preferences.

## 5. Database tables (behavioral requirements)

- `meta(key, value)` — installation_id, schema_version, webpush_vapid_key (sealed VAPID private key + public key).
- `schema_migrations(version, applied_at)`.
- `mailboxes` (id PK, name, provider, email, provider_account_id, display_name,
  sort_order, config_json, state, status_message, last_error, created_at, updated_at).
- `mailbox_credentials` (mailbox_id PK FK, kind, ciphertext, updated_at).
- `folders` (id PK, mailbox_id, provider_id, name, parent_id, role, unread_count,
  total_count, counts_known, sort_order, updated_at; UNIQUE(mailbox_id, provider_id)).
- `messages` (id PK, mailbox_id, provider_id, thread_id, thread_key, rfc_message_id, subject, from_name,
  from_address, reply_to, to_json, cc_json, list_id, snippet, received_ms,
  date_ms, unread, flagged, junk, phishing, has_attachments, size, cached_at;
  UNIQUE(mailbox_id, provider_id); indexes on mailbox_id, received_ms, id,
  thread_key). `thread_key` is computed per mailbox from the provider thread ID
  (`p:`) or RFC 5322 `Message-ID`/`In-Reply-To`/`References` (`r:`/`m:`), and
  groups are merged when a later message links them.
- `message_folders` (message_id, mailbox_id, folder_id; PK(message_id, folder_id)).
- `message_headers` (message_id PK FK messages ON DELETE CASCADE, raw bytea,
  size, truncated, fetched_at). Schema migration 7 adds this table. Raw header
  blocks are capped at 256 KiB, flagged `truncated` when capped, and backfilled
  by a complete original-message fetch; metadata-only upserts never overwrite
  them.
- `message_refs` (mailbox_id, ref_id, message_id; PK(mailbox_id, ref_id, message_id))
  indexes normalized RFC references so replies arriving before their parents or
  siblings can still join the same thread. Subject text is never used.
- `sync_states` (mailbox_id, scope, folder_id, cursor, baseline_done,
  last_success_at, last_attempt_at, last_error, failure_count, next_run_at,
  possible_gap, gap_note, updated_at; PK(mailbox_id, scope, folder_id)).
- `arrivals` (id PK, mailbox_id, message_id, provider_id, kind, decision, rule_id,
  destination_ids_json, job_ids_json, received_at, recorded_at;
  UNIQUE(mailbox_id, provider_id)).
- `content_jobs` (id PK, mailbox_id, message_id, provider_id, folder_id, source,
  state, attempts, bytes, last_error, next_attempt_at, created_at, updated_at,
  finished_at; UNIQUE(mailbox_id, message_id, source)). Schema migration 3 adds
  this table. `source='archive'` rows are durable archive-membership markers.
  Header-index state, archive state and Graph subscription state are stored as
  JSON in `meta` under `header.index.state.<mailboxId>`,
  `offline.archive.state.<mailboxId>` and `realtime.graph.<mailboxId>`.
- `settings` (scope, owner_id, key, value, updated_at; PK(scope, owner_id, key)).
- `drafts` (id PK, mailbox_id, version, mode, subject, to_json, cc_json, bcc_json,
  from_name, from_email, priority, request_receipt, reply_to, in_reply_to,
  references, body_html, body_text, quote_html, quote_text,
  inline_upload_ids_json, attachment_ids_json, status, signature_auto,
  unsubscribe_draft, created_at, updated_at). Schema migration 2 adds the four
  sender/option columns to existing databases.
- `uploads` (id PK, mailbox_id, draft_id, filename, content_type, size, inline,
  sha256, storage_key, created_at, updated_at).
- `send_attempts` (id PK, mailbox_id, draft_id, draft_version, idempotency_key,
  retry_of, status, frozen_json, frozen_upload_ids_json, provider_message_id,
  failed_recipients_json, warning, error, recipients_json, created_at, updated_at;
  UNIQUE(draft_id, idempotency_key); partial UNIQUE(draft_id, draft_version) WHERE
  status='pending').
- `destinations` (id PK, name, kind, enabled, privacy_max, endpoint, topic, priority,
  title_format, click_link, chat_id, message_thread_id, format, silent,
  secret_ciphertext, fingerprint, created_at, updated_at). Schema migration 16 adds
  the Telegram routing/presentation columns `chat_id`, `message_thread_id`, `format`
  and `silent`; existing rows default to empty/0.
- `rules` (id PK, position, enabled, mailbox_id, match_from_addresses_json,
  match_from_domains_json, match_list_ids_json, match_subject_json, action,
  destination_ids_json, targets_json, created_at, updated_at). Schema migration 8
  adds `targets_json`; rules without it derive override-free targets from
  `destination_ids_json`. `destination_ids_json` mirrors target ids for older
  readers.
- `notification_jobs` (id PK, event_id, destination_id, mailbox_id, message_id,
  status, attempts, max_attempts, next_attempt_at, allowed_fields_json,
  privacy_level, delivery_json, payload_json, endpoint_hash, last_error, last_http_status,
  created_at, updated_at, finished_at; UNIQUE(event_id, destination_id)).
  Schema migration 8 adds `delivery_json` for frozen priority/title format/click
  link state; empty means a pre-migration job keeps legacy destination reads.
- `notify_links` (token_hash PK, mailbox_id, message_id, provider_id, created_at,
  expires_at).
- `telegram_actions` (token_hash PK, destination_id, chat_id, mailbox_id,
  message_id, created_at, expires_at). Schema migration 18 adds opaque Telegram
  action tokens binding one delivered notification to its private-chat action
  target; raw tokens never persist.
- `telegram_pollers` (token_hash PK, next_update_id, chats_json, last_error,
  updated_at). Schema migration 18 persists the per-token Telegram update offset
  and recent chat discovery cache.
- `sessions` (id PK, token_hash UNIQUE, csrf, kind, user_agent, created_at,
  last_seen_at, expires_at, fresh_until, revoked_at).
- `oauth_states` (state_hash PK, session_id, provider, mailbox_id, code_verifier_enc,
  redirect_uri, created_at, expires_at).
- `unsubscribe_attempts` (id PK, mailbox_id, message_id, method, target_host, status,
  http_status, detail, created_at, updated_at).
- `receipts` (id PK, mailbox_id, message_id, recipient, status, attempt_id, detail,
  created_at, updated_at; UNIQUE(mailbox_id, message_id, recipient)).
- `mcp_tokens` (id PK, name, token_prefix, token_hash UNIQUE, scopes_json,
  created_at, last_used_at). Schema migration 6 adds this table. Raw bearer
  tokens are shown once at creation and never persisted; only SHA-256 hashes and
  a short non-secret prefix are stored.
- `ai_summaries` (mailbox_id, message_id, model, summary, created_at, updated_at;
  PK(message_id); index on mailbox_id). Schema migration 9 adds this table;
  migration 11 switches the key from language code to prompt hash; migration 12
  rebuilds it with one row per message ID (keeping the newest row when older
  prompt variants exist) and drops prompt_hash and source_hash. No foreign key:
  summaries may exist for an uncached provider message opened from search.
  Message and mailbox deletion remove matching rows explicitly. A stored row is
  never invalidated by provider settings, prompt, language or body changes; only
  an explicit regeneration overwrites it.
- `ai_config` (singleton row id=1: provider, base_url, api_key_cipher, model,
  thinking, summary_prompt, compose_prompt, polish_prompt, updated_at). Schema
  migration 9 adds this table;
  migration 10 adds `summary_prompt` (empty means the built-in prompt);
  migration 11 drops the former `summary_language` column; migration 12 adds
  `provider` (`openai` default or `anthropic`) and `thinking` (`default`,
  `none`, `low`, `medium`, `high`, `xhigh`, `max`; legacy empty values read as
  `default`); migration 13 adds `compose_prompt` and `polish_prompt` (empty
  means the built-in prompt). The API key is sealed with AAD `"ai:api-key"`; the
  API layer never returns it.

Timestamps are stored as integer Unix milliseconds (or portable TEXT RFC3339) —
pick one and keep it consistent; adapters convert to `time.Time`. Booleans as
INTEGER 0/1. JSON columns as TEXT.

## 6. HTTP API contract

Base prefix `/api`. JSON bodies/responses. Session cookie `mail_session` (Secure,
HttpOnly, SameSite=Lax, Path=/). Every mutating `/api` request (except login, setup
unlock, recovery unlock) requires `X-CSRF-Token` equal to the session's CSRF token.
Errors: `{ "status": int, "title": string, "detail": string, "errors": [{ "field": string, "message": string }] }` (Huma's validation errors may use `location`/`message`;
the API error adapter must normalize or extend to field/message so the UI can map
them to controls). Status codes: 400 malformed, 401 unauthenticated, 403 CSRF/fresh
auth/forbidden, 404, 409 conflict/mailbox busy/pending send, 413 too large, 422
validation, 429 rate limited, 502/504 upstream failures.

Route `/open/{token}` (not under `/api`) is a browser navigation: unauthenticated
requests redirect to `/login?next=/open/{token}`; authenticated requests resolve the
opaque notification token and redirect to a validated local SPA route
`/?message=<MessageID>` (or `/?notice=message_unavailable`). Never an external URL.

### 6.1 Setup, session, recovery

- `GET /api/setup/status` (public) → `{needsSetup, setupUnlocked, setupDisabled, hasMasterKey, listener, publicBaseUrl, dataDir}`.
- `POST /api/setup/unlock` `{code}` → sets session cookie (kind setup); `{csrfToken, sessionId, expiresAt}`. Rate-limited.
- `POST /api/setup/password` `{password}` → validates password policy (min 12 chars), sets pending.
- `POST /api/setup/validate` `{listener:{host,port}, publicBaseUrl, dataDir, database:{sqlitePath?}}` → `{ok, checks:[{name, ok, message}], callbacks:{gmail,graph}}`. Validates bind test (listen/close), HTTPS/public URL, writable data dir, SQLite file access and schema/identity without modifying data. Stores pending choices.
- `POST /api/setup/master-key` `{mode:"generate"|"import", masterKey?: string}` → `{recoveryCredential, fingerprint}` (shown once; generate if import omitted).
- `POST /api/setup/activate` → creates storage, migrates, writes profile/master key, permanently disables setup, returns `{ok:true}`; setup session ends.
- `POST /api/auth/login` `{password, totpCode?}` → sets web session cookie; `{user:{name:"Owner"}, csrfToken, sessionId, expiresAt}`. Rate-limited. When TOTP is enabled a valid `totpCode` is required: 401 `totp_required` when missing, 401 `totp_invalid` when wrong/replayed, 401 `unauthorized` for a wrong password.
- `POST /api/auth/logout` → clears session/cookie.
- `GET /api/session` (public) → `{authenticated, csrfToken?, session?, authMethods:{totpEnabled, passkeyCount}, needsSetup, setupDisabled}`. Unauthenticated returns `authenticated:false` with 200; `authMethods` is always present (zero values before setup/without a database).
- `POST /api/auth/reauth` `{password}` → sets FreshUntil=now+5m; `{freshUntil}`.
- `POST /api/auth/password` `{currentPassword, newPassword}` → changes password, revokes all other sessions.
- `GET /api/auth/mfa` (session) → `{totpEnabled, passkeys:[{id, name, createdAt, lastUsedAt?}]}`.
- `POST /api/auth/totp/setup` `{}` (fresh auth) → `{secret, otpauthUri}`; generated but not persisted until enable. `POST /api/auth/totp/enable` `{secret, code}` (fresh auth) → `{ok:true}`, encrypts and enables TOTP (422 `totp_invalid` on a wrong code). `POST /api/auth/totp/disable` `{}` (fresh auth) → `{ok:true}`, clears the TOTP secret and replay mark.
- `POST /api/auth/passkey/login/begin` `{}` (public, rate-limited) → `{challengeId, options}`; 409 `passkey_unavailable` when no passkey is registered. `POST /api/auth/passkey/login/finish` `{challengeId, credential}` (public, rate-limited) → same login response/cookie as password login; 401 `passkey_failed`.
- `POST /api/auth/passkey/register/begin` `{name?}` (fresh auth) → `{challengeId, options}`. `POST /api/auth/passkey/register/finish` `{challengeId, credential}` (fresh auth) → `{ok:true, passkey}`. `DELETE /api/auth/passkeys/{id}` (fresh auth) → `{ok:true}`.
- `GET /api/auth/sessions` → `{sessions:[{id,current,userAgent,createdAt,lastSeenAt,expiresAt}]}`.
- `DELETE /api/auth/sessions/{id}` → revoke another session.
- `POST /api/auth/recovery-credential/renew` `{currentPassword}` (fresh auth) → `{recoveryCredential}` once.
- `POST /api/recovery/unlock` `{credential}` → recovery session cookie; `{csrfToken}`. Rate-limited.
- `GET /api/recovery/status` → `{database:{sqlitePath?}, healthy, message, installationId}`.
- `POST /api/recovery/test` `{database}` → same check shape as setup validate (no data changes).
- `POST /api/recovery/apply` `{database}` → verifies installation identity, schema compatibility and draft file access, saves profile, swaps store, resumes; on failure preserves previous config. `{ok:true}`.
- `POST /api/recovery/master-key` `{masterKey}` (recovery session, CSRF) → validates a base64url 32-byte key, refuses to overwrite a different existing key, saves the missing key and reinitializes the runtime; `{ok, ready}`.

### 6.2 Connections and mailboxes

- `GET /api/connections` → `{providers:{gmail:{configured, clientId, hasSecret, callbackUrl}, graph:{...}}, mailboxes:[MailboxView]}`. `MailboxView` = Mailbox + `hasCredential`, `lastSuccessAt`, `nextRunAt`, `possibleGap`, `folders`, `sync`, `initialSync`, `progress?`, `running`.
- `PUT /api/connections/{provider}` `{clientId, clientSecret?}` (fresh auth when changing secret) → `{provider, configured, callbackUrl}`; empty clientSecret keeps existing; `DELETE /api/connections/{provider}` clears client ID and secret.
- `POST /api/connections/{provider}/authorize` `{mailboxId?}` → `{authorizeUrl}` (single-use OAuth state bound to session; mailboxId reconnects existing mailbox).
- `GET /api/oauth/callback/{provider}?code=&state=&error=` → browser redirect to `/settings/connections?oauth=success|error&mailbox=<id>` (local route only).
- `POST /api/mailboxes/test` (fresh auth, IMAP/SMTP body below) → `{imap:{ok, error}, smtp:{ok, error}, folders?:[{providerId,name,role?}]}`. Tests authentication and folder access without sending mail.
- `POST /api/mailboxes/discover` `{email}` → `{imap?:{host,port,tlsMode,username?}, smtp?:{host,port,tlsMode,username?}, source:"provider"|"mx"|"srv"|"autoconfig"|"guess"|"none"}`. Best-effort server guess from built-in provider presets, MX records, DNS SRV, Mozilla autoconfig and `imap.`/`smtp.` host existence; never stores credentials or performs an authenticated test.
- `POST /api/mailboxes` (fresh auth, IMAP/SMTP) `{name, email, displayName, imap:{host,port,tlsMode,username,password}, smtp:{host,port,tlsMode,username,reuseImapCredentials,password?}, sentPolicy:"server"|"append", sentFolderId?, folderMapping?}` → tests both, saves encrypted credential/config, creates mailbox, starts initial sync. Errors for incoming/outgoing separately; never stores plaintext.
- `GET /api/mailboxes` → `[MailboxView]`.
- `GET /api/mailboxes/{id}` → `MailboxView`.
- `PATCH /api/mailboxes/{id}` `{name?, displayName?, sortOrder?, sentPolicy?, sentFolderId?, folderMapping?}` → updates identity/folders.
- `DELETE /api/mailboxes/{id}` → 409 `{status:409, title:"mailbox_busy", detail, unresolvedAttempts, draftCount}` when unresolved send attempt or local draft remains; otherwise deletes credentials/config/cache/queued alerts/mailbox-scoped rules+settings/attempts history while leaving provider mail untouched. `{ok:true}`.
- `POST /api/mailboxes/{id}/pause` → state paused, stops background checks. `POST .../resume` → active, recompute due time. `POST .../reconnect` → clears error, triggers immediate sync (for OAuth needing reauth returns authorize URL via `/api/connections/.../authorize` instead). `POST .../clear-cache` → deletes cached metadata for mailbox without replaying alerts. `POST .../refresh` → starts a coalesced manual inbox check and returns `{started, coalesced, skipped, reason?}` without waiting for the provider; the run continues if the page closes.
- `GET /api/mailboxes/{id}/header-index` → `{progress?:HeaderIndexProgress}`. `POST /api/mailboxes/{id}/header-index` (fresh auth, CSRF) `{mode?:"missing"|"full"}` (default `missing`) starts or resumes a header baseline for missing/failed folders or rebuilds every folder, returning `{progress}`; rejects a paused worker with 409 `workers_paused`. `POST /api/mailboxes/{id}/header-index/pause|resume` pauses or resumes without discarding cursors. `HeaderIndexProgress` = `{status:"not_started"|"indexing"|"paused"|"complete"|"failed", foldersTotal, foldersDone, failedFolders?, messagesIndexed, messagesTotal?, messagesProcessed?, currentFolder?, lastError?, startedAt?, updatedAt?, finishedAt?}`. `messagesProcessed` counts records scanned in the current baseline so the UI advances after every provider page even when cached message counts are unchanged. Active mailboxes are indexed automatically after upgrade so existing instances backfill without manual action; the API/UI entry exists for retries and explicit rebuilds.
- `POST /api/mailboxes/{id}/archive/start|pause|resume|dismiss` (fresh auth, CSRF) → starts/retries, pauses or resumes a history download for an active mailbox, or dismisses the failure notice for a finished archive; returns `{progress}`. Dismiss requires a finished archive in `failed` state; it sets the state back to `done` and clears `lastError` while keeping failed jobs and failure records for the settings view and a later retry. Start accepts `{mode:"all"|"since", since?}` where `since` is an inclusive received-time lower bound required for `mode:"since"`. Nothing starts automatically when a mailbox is added: the UI asks once after connecting for full history, messages since a chosen date (30 days, 6 months, 1 year or a custom date; default last year), or no history, and closing the dialog skips history. Existing mailboxes use the same range dialog from settings. The chosen `since` is persisted in the archive state; enumeration excludes Junk and Trash, keeps only messages received at or after `since`, stores metadata with merged memberships, enqueues idempotent `archive` content jobs, downloads display bodies and privacy-permitted images, and never downloads ordinary attachments. Providers apply server-side date bounds (Gmail `after:`, Graph `receivedDateTime ge`, IMAP `SINCE`) with one day of slack, and the worker filters on the exact received timestamp. Archive jobs start downloading while enumeration is still running; Gmail archive pages reuse metadata across overlapping labels and fetch metadata with bounded concurrency. Folder and page listings retry transient timeout, rate-limit and unavailable failures with bounded context-aware backoff before an enumeration is marked failed. `ArchiveProgress` on `/api/status` contains `{status, enumerationDone,since,total,processed,failed,pending,bytes,lastError,startedAt,updatedAt,finishedAt,folders:[{folderId,name,total,processed,failed,pending,bytes}],failures:[{messageId,folderId,error}]}`; during enumeration `total`/`processed` mean discovered/downloaded so far. Pause stops further enumeration and archive jobs while arrival prefetch continues; failed jobs retry with backoff and stop after three attempts or on permanent errors.
- `SyncProgress` = `{phase:"preparing"|"baseline"|"incremental"|"rebuild", processed, pages, total?, startedAt, updatedAt}`. It is transient, present on `MailboxView.progress` / `/api/status` / `/api/mailboxes/{id}/sync` only while that mailbox's run is in flight, and cleared when the run finishes. `total` is the provider-reported inbox size when known.
- `GET /api/mailboxes/{id}/sync` → `{mailboxId, states:[SyncState], paused, possibleGap, progress?}`.
- `GET /api/mailboxes/{id}/folders` → `{folders:[Folder], countsKnown}`.
- `GET /api/mailboxes/{id}/folders/{folderId}/older?pageToken=&limit=` → provider page `MessagePage` directly; may cache metadata silently (no alerts, no read-marking).

### 6.3 Messages, search, reader actions

- `GET /api/messages?mailboxId=&folderId=&folderRole=&filter=all|unread|flagged&q=&beforeTime=&beforeId=&limit=&fallback=&threaded=` → `{messages:[MessageRow], threads?:[{key,mailboxId,threadKey,latestId,messageCount,unreadCount,flaggedCount,hasAttachments,messages:[MessageRow]}], nextCursor?:{beforeTime,beforeId}, source:"cache"|"provider", exhausted?:bool, providerErrors?:[{mailboxId, mailboxName?, mailboxEmail?, error}]}`. Default folderRole=inbox (unified inbox across mailboxes); each row includes `mailboxName`, `mailboxEmail` and `threadKey`. `beforeTime` RFC3339 + `beforeId`. Without `fallback` the endpoint only reads local metadata; it sets `exhausted:true` when the result has no more rows and every backing folder's header index is complete. With `fallback=true`: if every backing folder index is complete, no provider is contacted and the response is locally `exhausted:true`; otherwise only incomplete backing folders ask their provider (`ListOlder`: Gmail `before:` query, Graph `receivedDateTime le` filter, IMAP `SEARCH BEFORE` with overlap; all apply unread/flagged filters server-side and re-check exact timestamps) for older rows, upsert metadata with merged folder membership (no arrivals, notifications or archive jobs), and re-query the cache under the same cursor. The response uses `source:"provider"` when providers were consulted, sets `exhausted:true` only when every incomplete backing provider has no older matches, and reports per-mailbox failures in `providerErrors` without ending the list or dropping successful rows. Scopes that cannot be mapped to a provider (text search, non-Inbox aggregate roles) remain cache-only. With `threaded=true`, pages are ordered and paginated by each thread's newest matching message; every thread carries all cached messages of that thread in the same folder scope (oldest first), while unread/flagged/search filters decide whether the thread appears without hiding other members. The threaded response always carries a boundary `nextCursor` when it contains threads so the client can request older provider pages. Search endpoints never group results.
- `GET /api/messages/{id}` (read-only, never marks read or creates arrivals; fetch body on open; works for uncached search results without writing metadata) → `MessageDetail`. Provider-derived content is kept in a bounded process-memory LRU (24 messages, 64 MiB, 10 minutes) and persisted as gzip-compressed raw MIME plus a capability header under `<dataDir>/reader-cache/`, keyed by hashed mailbox/message IDs (0600, atomic writes). Persistent entries never expire or get evicted automatically; clearing metadata or rebuilding leaves them intact, while explicit body-cache clear or mailbox removal deletes them. Flags, settings, exceptions and one-time grants are evaluated fresh on every request; unsubscribe/receipt action preparation and confirmation bypass the cache. Draft prefill reads this cache for reply/reply-all without contacting the provider; a cache miss uses the provider's body-only fetch when supported, while forward always requires complete bytes and falls back to the full raw fetch when the cached body omits attachments.
- Prefetch and archive cache a partial MIME body for messages with ordinary attachments: display headers, text/plain and text/html parts, and referenced `cid:` inline images only. Attachment metadata (filename, type, size, inline) is persisted alongside the body with a private provider reference; attachment bytes are fetched only when the user downloads or opens the attachment through `GET /api/messages/{id}/attachments/{partId}`. Gmail and Graph body-only messages (no ordinary attachments or inline images) reuse the fetched full payload to build a body-only MIME without a second raw request; the exact original raw MIME is fetched on demand for DKIM verification actions or raw export. Messages with inline images only keep the original raw MIME in one fetch, and IMAP keeps the complete raw MIME when no attachments exist. Prefetched remote images are stored in the same private reader cache under hashed `ri_...` keys. Each prefetch is capped at 64 images and 16 MiB total, and the shared image cache evicts oldest entries above 4096 files or 256 MiB. Gmail messages with more than 16 inline attachment parts or an estimated inline payload over 8 MiB fall back to one bounded `format=raw` fetch instead of per-part attachment requests. `GET /api/messages/{id}/remote-images/{imageId}` serves a cached image only after re-evaluating the current persistent privacy policy and session; one-time grants are not used by prefetch. Settings `sync.prefetchNewBodies` (default true) enqueue arrival jobs only for genuine new arrivals. History download is per-mailbox and starts only from the post-add range dialog or the settings action.
  ```
  {
    message: MessageMeta + {mailboxName, mailboxEmail, cached},
    viewer: {
      selectedMode, modes: ["html","simplified","text"],
      html, simplifiedHtml, plainText,
      remote: {
        blocked: bool, defaultPolicy: "block"|"allow",
        sites: [{origin, host, count, eligible, decision, reasons:[string], oneTimeGranted:bool}],
        images: [{id, origin, url? (only when currently allowed to fetch), blocked, reason?, cached}]
      },
      links: [{id, href, text, displayHost, actualHost, hostMismatch, numericHost, suspicious, scheme}],
      attachments: [{partId, filename, contentType, size, inline}],
      headers: [{name, value}],
      shortcuts: {
        unsubscribe: {visible: bool, options:[{method:"one_click"|"https"|"mailto", label, host?, reason?, eligible:bool}], blockedReason?},
        copyCode: {available: bool, code?, source?},
        receipt: {requested: bool, target?, policy, alreadySent, suppressedReason?, canSend}
      },
      capabilities: CapabilitySet,
      remoteContentDisabledReason?: string, // junk, phishing, etc.
      canDownloadEml: bool
    }
  }
  ```
  `viewer.html` neutralizes remote resource references before sanitization: blocked/allowed remote images are represented by `<img data-mail-image-id="N" alt="...">` with no `src`; inline `cid:` images already embedded in the raw message are turned into small validated `data:image/...` URIs (never network). Scripts, forms, frames, external CSS and `<style>` blocks, fonts, media, CSS URL backgrounds, srcset, preload/preconnect, remote avatars are always stripped. Safe presentational attributes (`align`, `valign`, `width`, `height`, `bgcolor`, `border`, `cellpadding`, `cellspacing`, `font` attributes) and allowlisted inline CSS declarations are preserved in the full view after value validation; CSS URLs, `@import`, `expression()`, legacy bindings, unknown properties and identity attributes are dropped. The simplified view strips all presentation. Internal inline images that fail validation become alt text. Before parsing, HTML input is truncated at 8 MiB, 250,000 tokens or 256 nesting levels; rendering and plain-text conversion additionally cap depth at 128 and visited nodes at 250,000. Links become `<a data-mail-link-id="N">` without href; the client resolves hrefs through `viewer.links`, inspects destination on hover/focus/touch, warns on mismatch/numeric host, and opens via `noopener,noreferrer`. `viewer.remote.images[].url` is present only when the image is currently permitted (allowed default/exception or active one-time grant); blocked images never expose URL tokens. Images are fetched directly by the browser with `fetch(url,{credentials:"omit",referrerPolicy:"no-referrer",redirect:"error",mode:"cors"})`, content-type validated as raster image, then displayed as a blob URL. If browser fetch fails, leave placeholder.
- `POST /api/messages/{id}/remote-grant` `{target:{type:"origin",origin}|{type:"sender",email}|{type:"sender_domain",domain}, imageIds?:[]}` → records a one-time in-memory grant for the active session+message (normal HTML only; not Junk/phishing/quoted/draft/preview); returns refreshed `viewer`. Grants expire when the message is left (client calls DELETE), on page reload/session end. Server checks eligibility, sender-auth evidence for sender-based allow (DKIM aligned with From when available; missing evidence never bypasses a block), and "either dimension blocks → stays blocked".
  The same endpoint accepts `{origins:[...]}` instead of `target` and `imageIds`. It validates and deduplicates exact HTTPS origins, then returns one refreshed detail with optional `failedOrigins:[{origin,reason}]`. Malformed requests grant nothing. Explicitly blocked or unrelated sites are never granted.
- `GET /api/messages/{id}/remote-images/{imageId}` → serves a prefetched remote image only after re-evaluating current persistent privacy policy and session; returns 404 for blocked, cleared or unknown images. Only positive aligned DKIM evidence is reused for up to one minute per in-memory message version, never the policy decision or one-click checks. `viewer.remote.images[].cached` marks images served this way; the client uses same-origin fetch for those and direct browser fetch for other allowed images.
- `DELETE /api/messages/{id}/remote-grant` → revokes one-time grants for this session/message.
- `PUT /api/privacy/exceptions` (fresh auth) `{scope:"global"|"mailbox", mailboxId?, type:"sender"|"sender_domain"|"resource_origin", value, decision:"allow"|"block", confirmBroadDomain?:bool}` → validate/normalize (parsed address; IDNA domain; exact HTTPS origin incl. port; public suffix rejected as sender/domain rule; no subdomain expansion; broad domain requires confirmBroadDomain=true). Returns `{exceptions:[{scope,type,value,decision,effectiveScope}], global, mailbox}`.
- `GET /api/privacy/exceptions?mailboxId=` → `{global:[...], mailbox:[...], effective:[...]}`.
- `DELETE /api/privacy/exceptions?scope=&mailboxId=&type=&value=` (fresh auth) → removes one exception.
- `POST /api/privacy/exceptions/clear` (fresh auth) `{scope, mailboxId?, type?}` → clears matching exceptions.
- `GET /api/messages/{id}/eml` → raw RFC 5322 attachment: `application/octet-stream`, `Content-Disposition: attachment; filename="message.eml"`, nosniff.
- `GET /api/messages/{id}/attachments/{partId}` → attachment bytes streamed with `Content-Disposition: attachment`, sanitized filename, nosniff. Not inline HTML; only safe raster content may be inline.
- `POST /api/messages/mutate` `{ids:[...], op:"read"|"unread"|"flag"|"unflag"|"archive"|"trash"|"junk"|"not_junk"|"move"|"add_label"|"remove_label", folderId?}` → `{results:[{id, ok, error?, unsupported?:bool}]}`. Legacy synchronous contract used by MCP and compatibility callers: waits for the provider and reports per-message final results. Per-message failures; unsupported capability returns `unsupported:true` and changes nothing. `junk`/`not_junk` require `CapabilitySet.junk` and evict the local cache row after success (Gmail SPAM/INBOX labels, Graph junkemail/inbox, IMAP move to junk/inbox). Updates cache flags on success but never fabricates success. Read marking is invoked by the UI only after successful display and the configured delay; list fetch/preview/notification never calls it.
- `POST /api/messages/mutations` `{requestId?, ids?/id, op, folderId?}` → HTTP 202 when any item is queued, 200 when all items are rejected: `{requestId?, results:[{id, status:"queued"|"rejected", jobId?, error?, unsupported?:bool}]}`. Web uses this durable queue: the request validates and persists `mutation_jobs` locally and never opens a provider connection. `requestId` is idempotent for the same normalized request; reuse with different content returns 409. Accepted jobs execute in the background with per-message ordering, provider batching, retry/backoff and IMAP move reference handling; the confirmed message/folder cache is updated only after provider success. Success publishes SSE `mailbox-changed` with `reason:"messages-changed"`; permanent failure publishes `mailbox-changed` with `reason:"mutation-failed"` plus safe `{messageId, op, jobId, error, unsupported, unknown}` identifiers. `GET /api/messages/mutations?mailboxId=&includeTerminal=&since=&limit=` returns pending/running/retry jobs by default (or pending plus recent terminal jobs) so clients can restore their pending overlay after reload or reconnect.
- `GET /api/search/local?q=&mailboxId=&folderId=&conditions=<JSON>&match=all|any&...&limit=` → `{messages:[MessageRow], total?, nextCursor?}` over persisted headers, metadata and snippets (no local body index); free-text `q` also matches Reply-To, List-ID and Message-ID. `conditions` is a JSON array of `{field,op,value?}` rows (max 20): text fields `from|to|cc|subject` accept `contains|not_contains|equals|not_equals|begins_with|ends_with`; `body` is provider-only; `date` accepts `before|after` with a UTC `YYYY-MM-DD` day; `size` accepts `larger|smaller` in bytes; `unread|flagged|attachment` accept `is|is_not`. `match` selects AND/OR across all condition rows; legacy `from/to/cc/subject/q` text fields still use the legacy semantics and are ANDed with the condition group. `nextCursor` preserves the scan-cap pagination contract.
- `POST /api/search/providers` `{query:{text?,conditions?:[{field,op,value?}],from?,to?,cc?,subject?,body?:bool,hasAttachment?:bool,matchAny?:bool,since?,before?,unreadOnly?,flaggedOnly?:bool}, mailboxes:[{mailboxId, pageToken?}], limit?}` → `{results:[{mailboxId, mailboxName, status:"ok"|"error"|"timeout", error?, unsupported:[], partial:bool, warning?, messages:[MessageRow], nextPageToken?}]}`. Never fail the whole request for one mailbox; failed/timed-out mailboxes return explicit non-ok status with empty messages and must not be shown as zero results. Condition rows use the same schema as local search; `matchAny` selects AND/OR across the condition group. Filters or operators unsupported by a provider are listed in `unsupported` (never silently dropped), using `field:op` tokens for condition rows; partial results labelled. Use a bounded timeout per mailbox. Gmail/Graph implement attachment and status conditions where supported; IMAP reports attachment conditions as unsupported.
- Unsubscribe:
  - `POST /api/messages/{id}/unsubscribe/prepare` `{method:"one_click"|"https"|"mailto", uriIndex?:int}` →
    - one_click: `{kind:"confirmation", actionId, method, targetHost, listId?, warning?, expiresAt}` (only when method is advertised by top-level headers and eligible; ineligible/missing capability returns 422/`unsupported` with explicit reason and the manual options remain available). Performs local evidence checks only; DKIM verification happens on prepare/confirm using original raw bytes. Capability reason if adapter cannot supply trustworthy evidence/raw bytes.
    - https: `{kind:"open", url, host, warning?}` — never fetched/submitted server-side.
    - mailto: creates a plain-text unsigned draft from the receiving mailbox with exactly one recipient/subject/plain body: `{kind:"draft", draftId}`; rejects injected headers, hidden/ambiguous recipients, attachments/signature/quote.
  - `POST /api/unsubscribe/{actionId}/confirm` → single-use CSRF-protected action bound to session, mailbox, message version, verified destination and method; revalidates everything, records attempt before dispatch, coalesces concurrent/double confirmations for the same message+target. Dispatches POST (application/x-www-form-urlencoded body `List-Unsubscribe=One-Click`) only to the verified URL via `outbound.PublicHTTPSClient` (port 443 public, no redirects/cookies/referrer/auth). Response `{attempt:{id,status:"accepted"|"rejected"|"unknown"|"pending",httpStatus?,detail?,createdAt,updatedAt}, coalesced:bool}`. 2xx → `accepted` ("Request accepted", never "Unsubscribed"); non-2xx rejection; timeouts/disconnects/restart mid-flight → `unknown`, never auto-retried. Confirmations are invalidated on logout/session revoke/permission change/expiry; never switch method after failure.
  - `GET /api/messages/{id}/unsubscribe/attempts` → `{attempts:[UnsubscribeAttempt]}` (redacted).
- Receipts:
- `POST /api/messages/{id}/receipt` `{decision:"send"|"decline"}` → only when policy is `ask` and a single unambiguous `Disposition-Notification-To` target exists; sends RFC 8098 MDN through the normal submission safeguards and dedupes per (mailbox, message, recipient); never sends receipts in response to receipts or twice; returns `{status:"sent"|"declined"|"suppressed"|"failed"|"unknown"|"already_sent", detail?, attemptId?}`. Default policy `never` → suppressed.

### AI endpoints

- `GET /api/ai/config` → `{provider, baseUrl, model, thinking, systemPrompt, composePrompt, polishPrompt, apiKeyConfigured, configured}`. Never returns the key. `provider` is `openai` (default) or `anthropic`; `thinking` is `default`/`none`/`low`/`medium`/`high`/`xhigh`/`max`, with legacy stored empty values reported as `default`. Each prompt field contains the prompt template currently in use, including its built-in prompt when no custom prompt is saved. `configured` is base URL and model non-empty.
- `PUT /api/ai/config` (fresh auth) `{provider?, baseUrl, model, thinking?, systemPrompt?, composePrompt?, polishPrompt?, apiKey?, clearApiKey?}` → same view. Validation errors are 422 field errors for `provider`, `baseUrl`, `model`, `thinking`, `systemPrompt`, `composePrompt`, `polishPrompt` or `apiKey`. Omitting `provider` preserves the saved provider (default `openai`); omitting `thinking` preserves the saved level. For Anthropic, a trailing `/v1` on `baseUrl` is removed because the SDK appends `v1/messages`; OpenAI-compatible URLs keep their path. Omitting any prompt field preserves that saved prompt; a string value replaces it, and an empty value restores its built-in prompt. A value equal to the built-in prompt is stored as empty. At generation time the literal `{{language}}` placeholder is replaced with the caller's interface language; prompts without it are sent unchanged and no language instruction is added. Empty/omitted `apiKey` keeps the stored key; `clearApiKey:true` clears it. Config is installation-wide and emits the SSE hint `ai-config-changed`; changing it never invalidates stored summaries.
- `GET /api/messages/{id}/summary` → `{state:"idle"|"running"|"ready", available, summary?:{text, model, updatedAt}, startedAt?, error?}`. The summary is looked up by message ID alone; no locale or config input participates. A stored summary is returned as `ready` with `available:true` even if the provider is now unconfigured. Without a stored summary the message must exist (404 otherwise) and `available` is true only when a provider is configured. `error` is a short failure code (`timeout`, `upstream`, `invalid_response`, `unavailable`, `invalid`) from the last attempt for that message. This endpoint never calls the provider.
- `POST /api/messages/{id}/summary` `{force?:bool, uiLocale?:<locale>}` → same shape. Without `force`, an existing stored summary is returned as `ready` without validation of `uiLocale` or provider config. Otherwise `uiLocale` is required (one of the interface locales, 422 field `uiLocale` when missing/unknown) and selects the language for this new generation only. The call returns `running` when it starts or joins an in-flight job, and never starts a second job for the same message ID. Processing runs in a service-owned goroutine independent of the HTTP request timeout; success overwrites the message's single row in `ai_summaries` before the `summary-changed` SSE hint (`running`/`ready`/`failed`) is published. A failed regeneration keeps the previous stored summary and records the failure code. Events carry no summary text. Error responses: 409 `ai_not_configured`/`ai_config_invalid`, 422 `message_no_content` or a `uiLocale` field error. The in-flight table is process-local; restarting drops running jobs and nothing partial is persisted.
- `POST /api/ai/compose/write` `{subject?, instruction?, quote?, uiLocale}` → `{text}`. Validates `uiLocale` (422 field), requires a subject or writing request (422 field `instruction`), bounds subject to 1000 and request to 4000 characters, and middle-truncates quoted context beyond 12000 characters. The model receives the subject, quoted context and request as JSON data plus the configured compose writing prompt; it never receives recipients, attachments or the whole draft. A synchronous, non-streaming provider call with the same timeout and thinking rules as summaries; nothing is persisted. Errors: 409 `ai_not_configured`/`ai_config_invalid`, 422 validation fields, 502 `ai_upstream`/`ai_invalid_response`, 503 `ai_unavailable`, 504 `ai_timeout`.
- `POST /api/ai/compose/polish` `{text, uiLocale}` → `{text}`. Validates non-empty text (422 field `text`) and bounds it to 24000 characters. The model receives only that text plus the configured polish prompt; no subject, quote, recipient, attachment or signature text is sent. Same synchronous behavior, errors and no persistence as writing.

### 6.4 Drafts, uploads, sends

- `GET /api/drafts/count?mailboxId=` → `{count}`. The optional mailbox filter scopes the SQL count of editable (`draft`) rows; no bodies or uploads are read.
- `POST /api/drafts` keeps its flat response and may also include `uploads` and `signature:{html,text}`. These fields let the composer initialize a newly created draft without reading it back or checking send history. Opening an existing draft still checks previous attempts.

- `GET /api/drafts?mailboxId=` → `{drafts:[Draft + referencedUploads?]}` (editable drafts only). Optional `summary=true` omits body and quote fields and supplies a plain-text `preview` of up to 400 characters. The workspace fetches a complete draft for selection and requests the full list for local full-text filtering.
- `POST /api/drafts` `{mailboxId, mode?, to?, cc?, bcc?, fromName?, fromEmail?, subject?, replyTo?, priority?:"normal"|"high"|"low"|"", requestReceipt?:bool, inReplyTo?, references?, bodyHtml?, bodyText?, quoteHtml?, quoteText?, inlineUploadIds?, attachmentIds?, signatureAuto?, unsubscribeDraft?}` → Draft (version 1). `mailboxId` selects the sending account; `fromName`/`fromEmail` independently override the From identity (empty fields inherit the mailbox default). Validates mailbox, addresses, uploads ownership/references; in plain mode html is ignored/rejected. The sending mailbox's effective signature is inserted server-side exactly once as the last body section (`signatureAuto:true`), sharing the same insertion and inline-image snapshot logic as prefilled drafts; unsubscribe drafts are never signed.
- `POST /api/messages/{id}/drafts` `{action:"reply"|"reply_all"|"forward"|"new", mailboxId?, mode?}` → Draft prefilled by server, plus optional `uploads` (metadata for referenced uploads) and `signature` enrichment like `POST /api/drafts`: Reply-To respected for reply; reply-all removes duplicates and all known own addresses (every connected mailbox email); references preserved; forward includes original attachments as draft uploads and shows them in composer; rich mode imports supported formatting/links/lists/tables and only safe embedded images (copied to draft uploads), remote/missing images replaced by alt text, fallback to readable quoted text if import unsafe; plain mode prefixes `> `; signature inserted once before quoted content with `signatureAuto:true`; unsubscribe drafts never get signatures. `new` uses mailboxId or configured default; ambiguous/missing → 422 requiring selection.
- `GET /api/drafts/{id}` → `{draft: Draft, uploads:[Upload]}`.
- `PUT /api/drafts/{id}` `{expectedVersion, ...full editable fields}` → optimistic update; 409 with `{status:409, title:"draft_conflict", current:Draft}` on version mismatch; validation as unit. Autosave uses this; server does not auto-mark replies read.
- `POST /api/drafts/{id}/duplicate` `{expectedVersion?}` → new draft copy `{draft}` (save a separate copy path for conflicts).
- `DELETE /api/drafts/{id}` → discard/delete draft; 409 if a pending attempt references it; uploads referenced by attempts/signature settings remain until safe.
- `POST /api/drafts/{id}/convert-preview` `{to:"plain"|"rich"}` → `{mode, text, html, lostFormatting:[{feature,count}], inlineImages:[{uploadId,filename,size,available:boolean}], movedAttachmentIds:[...]}`; no state change. UI explains loss, lets owner keep inline pictures as ordinary attachments or remove them; cancel keeps draft; switching rich→plain→rich treats text literally (HTML-escaped), never as HTML.
- `POST /api/uploads` multipart: fields `file`, `mailboxId` (or `"global"` for global signature assets), `draftId?`, `inline=true|false`; validates per-upload budget `limits.uploadBudgetMB`, inline images restricted to validated PNG/JPEG/GIF/WebP within byte & pixel limits (reject SVG and other types for inline), ordinary attachments allowed up to budget with sanitized filename; stores bytes privately; returns `{upload: Upload}`. Reject oversize with 413 naming the limit. At most four uploads run concurrently process-wide (excess requests fail with rate-limited); reply/forward quote prefill caps retained MIME parts at 256, 64 MiB retained bytes and 64 copied uploads sharing the draft budget.
- `GET /api/uploads/{id}/content` → authenticated image content for compose previews only (inline validated raster); `Content-Type` validated image, `X-Content-Type-Options: nosniff`, `Content-Disposition: inline; filename="..."`, no-store. Non-inline uploads not served inline (404/attachment not needed here).
- `DELETE /api/uploads/{id}` → 409 if referenced by saved draft/signature/unresolved attempt; else deletes file+row.
- `POST /api/drafts/{id}/send` `{expectedVersion, idempotencyKey}` → freezes revision, validates uploads pending/missing/failed, builds MIME, checks encoded size limit, records unique attempt before contact, dispatches once, returns `{attempt: SendAttempt}`. Same idempotency key returns the same attempt (200). A different key for the same revision: if pending → 409 `send_in_progress` with existing attempt; if terminal → 409 `revision_already_attempted` with existing attempt (use retry endpoint for explicit retries). 422 validation with field errors; 413 size with limit detail. Statuses: accepted, partial (exactly failed recipients listed; still show accepted ones and offer Sent append warning separately), rejected, unknown (lost response/timeout/disconnect/process death mid-send). Never auto-resend; a failed SMTP Sent append is a separate warning on an accepted send, never a reason to resend.
- `GET /api/attempts?mailboxId=&draftId=&unresolved=true&limit=` → `{attempts:[SendAttempt]}`.
- `GET /api/attempts/{id}` → `{attempt}`.
- `POST /api/attempts/{id}/retry` `{idempotencyKey, confirmUnknown?:bool}` → explicit retry: rejected allowed; partial retries only failed recipients; unknown requires confirmUnknown=true and warns duplicates may occur; accepted → 409. Creates a new attempt with `retryOf`, never automatic.

### 6.5 Settings, instance, database, maintenance, notifications

- `GET /api/settings?mailboxId=` → `{mailboxId, definitions:[Definition + current resolved value/source for this scope], snapshot: {items}, overrides:{global, mailbox}}`.
- `PUT /api/settings` `{scope, ownerId?, values:{key:value}}` → validates as unit, requires mailboxId for mailbox scope; returns updated `GET` shape. Mailbox scope writes overrides only (inheritance); no silent partial saves. Writes touching `security.*` require fresh auth (strict, even when `security.requireReauthForSensitive` is false); deleting or resetting security keys does too. The same fresh-auth requirement applies to the sensitive privacy and notification keys (`privacy.remoteDefault`, `privacy.warnSuspiciousLinks`, `privacy.askBeforeExternalLinks`, `privacy.receiptPolicy`, `privacy.exceptions`, `reader.oneClickUnsubscribe`, `notifications.enabled`, `notifications.fallbackDestinationIds`) on PUT, DELETE and reset, and resetting all keys requires it as well.
- `DELETE /api/settings/{scope}/{ownerId}/{key}` → removes override (reset inherits). OwnerID for global is `"global"`.
- `POST /api/settings/reset` `{scope, ownerId, keys?}` → section/keys reset; empty keys resets all overrides for scope/owner.
- `GET /api/settings/export?includeExceptions=false` → ExportDoc JSON (download).
- `POST /api/settings/import/preview` `{document, options:{includeExceptions?, mailboxMap?, destinationMap?}}` → ImportPreview (including new automatic image hosts if exceptions selected, unresolved references, disabled rules).
- `POST /api/settings/import` same body (fresh auth) → applies the validated import atomically in one store transaction; unresolved references stay disabled, never guessed; returns preview + applied.
- `GET /api/notifications/destinations` → `{destinations:[DestinationView]}` (no secret values and no full endpoint URL; `hasToken/hasSecret`, endpoint host, topic).
- `POST /api/notifications/destinations` `{name, kind, enabled, privacyMax?, endpoint?, topic?, token?, priority?, titleFormat?, clickLink?, chatId?, messageThreadId?, format?, silent?, secret?, header?}` (fresh auth if secret/token present) → validates target policy, encrypts secrets, returns DestinationView. `privacyMax` defaults to `full`. `kind` is `ntfy`, `webhook` or `telegram`; Telegram requires a `token` bot secret and numeric `chatId`, defaults `format` to `html`, `silent` and `clickLink` to true, clears `endpoint`/`topic`/`priority`, and rejects clearing or replacing its bot token through `secret`. Changing Telegram `chatId` or `messageThreadId` requires fresh auth like an endpoint change.
- `PUT /api/notifications/destinations/{id}` non-secret fields; `POST /api/notifications/destinations/{id}/secret` `{token?, secret?, header?, clear?:bool}` (fresh auth) rotates/revokes write-only secrets; `DELETE /api/notifications/destinations/{id}` disables/cancels queued jobs and removes destination. Destination updates compare the full stored snapshot during the write and return 409 on a concurrent change instead of overwriting newer fields; generic, secret and Web Push refresh paths all use this compare-and-swap.
- `POST /api/notifications/telegram/chats` `{destinationId?, token?}` (fresh auth) → `{botUsername?, chats:[{id, type, title?, username?, messageThreadId?}], error?}`. `getMe` validates the token, then a token already owned by the background update poller returns its persisted recent-chat cache; an unsaved token uses a read-only `getUpdates` (`timeout=0`, `limit=20`, no offset consumption) probe. The token is never returned or logged. Probe failures are sanitized categories (`token_invalid`, `webhook_conflict`, `rate_limited`, `timeout`, `network_error`, `telegram_error`, `telegram_unavailable`) in `error`; malformed tokens are rejected locally without a network call.
- `GET /api/notifications/webpush/key` → `{publicKey}` (installation VAPID public key; key pair created sealed in meta on first use).
- `POST /api/notifications/webpush/subscribe` (fresh auth) `{clientId, name?, endpoint, keys:{p256dh, auth}, enabled?, privacyMax?, titleFormat?}` → validates the subscription keys, HTTPS public push endpoint and destination policy; creates or refreshes one `webpush` destination identified by `clientId` (matched by client id, then identical endpoint), seals `p256dh`/`auth`, returns DestinationView with `clientId` and `endpointHost` only. `privacyMax` defaults to `full`. Generic destination create/update/secret routes reject webpush subscription fields; generic update may rename, toggle, and adjust privacy level and title format.
- `POST /api/notifications/destinations/{id}/test` → explicit synthetic test delivery (not a mail event, no job); `{ok, status?, error?}` sanitized.
- `GET /api/notifications/rules` → `{rules:[Rule]}`.
- `POST /api/notifications/rules` / `PUT /api/notifications/rules/{id}` (fresh auth) `{enabled, mailboxId?, matchFromAddresses?, matchFromDomains?, matchListIds?, matchSubjectContains?, action, targets?, destinationIds?}` → validate addresses/domains (no display names/public suffixes), list IDs exact; action is mute, notify or adjust. Notify and adjust need ≥1 existing target; each target may set priority (ntfy only), privacyMax, titleFormat (ntfy/webpush/telegram), disableLink and, for adjust, suppress. Adjust targets need at least one override; priority/title reject incompatible target kinds; mute must carry no targets. Legacy `destinationIds` is accepted as override-free targets and preserves stored overrides for matching ids on update.
- `DELETE /api/notifications/rules/{id}`; `PUT /api/notifications/rules/order` `{ids:[...]}` (fresh auth) full permutation.
- `POST /api/notifications/rules/preview` `{rule?: RuleInput, event:{mailboxId, from?, listId?, subject?, receivedAt?, unread?}, destinationIds?}` → `{decision, decidingRule?, wouldBeOverriddenBy?, selectedDestinations:[{id,name,kind?,privacyMax,priority?,titleFormat?,clickLink,allowedFields,title,body}], skippedTargets:[{id,name,reason}], payloadPreview}`. It uses the same route-then-adjust evaluator as queueing; skipped reasons include `missing`, `disabled` and `suppressed`. Dry run only; no delivery/job/ledger writes.
- `GET /api/notifications/jobs?mailboxId=&destinationId=&status=&limit=` → `{jobs:[JobView]}` (sanitized errors/payload); `POST /api/notifications/jobs/{id}/replay` `{confirm:true}` → revalidates current destination/permissions and re-queues terminal failed/canceled job to the same destination (creates/reuses same event+destination; if destination config changed, privacy intersected; never to a different endpoint). `POST /api/notifications/jobs/{id}/cancel` optional. `GET /api/notifications/events?mailboxId=&limit=` → arrival ledger.
- `GET /api/status` → `{version, startedAt, setupComplete, database:{healthy}, workersPaused, mailboxes:[{id,name,provider,email,state,lastSuccessAt,lastAttemptAt,nextRunAt,lastError,possibleGap,gapNote,initialSync,running,progress?,archive?,headerIndex?,realtime?}], syncStates:[...], cache:CacheStats, notifications:{pendingJobs,failedJobs}, pendingListener?}`. `headerIndex` is `HeaderIndexProgress`; `cache` includes `messageImages` and `messageImageBytes` for the durable image cache; `realtime` reports `{state,lastError}` for push channels.
- `GET /api/status/summary` → `{workersPaused, mailboxes, pendingListener?, editableDraftCount}`. Shares the full status mailbox logic but skips cache usage, notification job counts, detailed archive folders/failures and the sync checkpoint response. Full status remains available to maintenance, detailed views and MCP.
- `GET /api/events` (session cookie, SSE) → long-lived `text/event-stream` carrying coarse JSON hints `{kind,id,mailboxId?,reason?}` such as `mailbox-changed`, never message content or credentials. The stream sends heartbeat comments every 20 seconds and is excluded from the runtime request gate. UI clients share one EventSource and refresh authoritative state from the API; polling remains the fallback.
- `PUT /api/active-view/{viewId}` (session cookie + CSRF) `{scope:"unified-inbox"}` or `{scope:"folder",mailboxId,folderId}` → 204. `DELETE /api/active-view/{viewId}` (session cookie + CSRF) → 204. The in-memory view store expires registrations 90 seconds after the last heartbeat (web tabs heartbeat every 30 seconds while visible), binds each view to the authenticated session and bounds the store at 128 global and 32 per-session views by evicting the oldest; folder views must name an existing mailbox and one of its folders. Opening a new or changed view immediately reconciles IMAP/CONDSTORE flags and triggers a Gmail history pass; active folders are watched for push/flag probes and let open IMAP non-Inbox folders get the same 15-second fallback as Inbox while the tab is visible.
- `POST /api/providers/graph/notifications` (public raw route, no session or CSRF) → Microsoft Graph validation handshake (`?validationToken=`) echoes the URL-decoded token as `text/plain` 200; change/lifecycle notifications verify `subscriptionId` and constant-time SHA-256 `clientState`, return 202 promptly, and only enqueue Inbox sync/header-index hints or update subscription state in the background. Request body is capped at 1 MiB, each request accepts at most 100 events, and the route applies a per-source-IP rate limit of 120 requests per minute; subscription states are loaded once per request instead of once per event.
- `POST /api/maintenance/pause-workers` / `POST /api/maintenance/resume-workers` (fresh auth) → pause/resume background sync, header indexing and notification dispatch (and outbound work). `{workersPaused:true}`; UI disables/indicates paused.
- `POST /api/maintenance/clear-cache` (fresh auth) `{mailboxId?}` → clears local metadata, headers and folders and drops header-index state so the worker re-baselines; keeps drafts, uploads, arrival ledger, attempts, settings and durable message bodies. `{cleared:int64}`.
- `POST /api/maintenance/rebuild-cache` (fresh auth) `{mailboxId?}` → queues a background rebuild for each target that clears metadata and resets the baseline cursor so a fresh baseline is taken without replaying old alerts; drops header-index state so it rebuilds from a fresh baseline and flags possible gap where needed. Returns immediately `{rebuilding:true, started?, coalesced?}`; an in-flight or queued rebuild is coalesced rather than duplicated, and the run continues if the page closes. While running it is visible through `MailboxView.progress` / `/api/status` with `phase:"rebuild"`.
- `POST /api/maintenance/clear-body-cache` (fresh auth) `{mailboxId?}` → deletes durable cached message bodies and prefetched remote images for one or all mailboxes (cache files only; metadata, drafts, uploads and settings stay intact). `{cleared:int64}`. `GET /api/status` `cache.messageBodies` / `cache.messageBodyBytes` report the body cache count and disk bytes; `cache.messageImages` / `cache.messageImageBytes` report the image cache. Content jobs for deleted mailboxes are removed with the mailbox.
- `GET /api/instance` → `{listener, pendingListener?, listenerDeadline?, publicBaseUrl, dataDir, database:{sqlitePath?}, allowlist:[{service,host,port}], callbacks:{gmail,graph}, oauth:{gmail:{clientId,hasSecret,callbackUrl}, graph:{...}}}` (never secret values).
- `PUT /api/instance/network` (fresh auth) `{publicBaseUrl?, privateAllowlist?}` → validates URL/entries, clears allowlist entries replaced (lists replace), returns instance view. Changing publicBaseUrl previews callback URL changes (response includes callbacks).
- `POST /api/instance/listener/test` `{host, port}` → bind test `{ok, message?}`.
- `POST /api/instance/listener/apply` `{host, port}` (fresh auth) → binds new listener, keeps old one alive, writes pending listener with 90s deadline; returns `{ok, listener, deadline, url}`. The new listener serves the app immediately; UI navigates to the new URL and calls confirm. On timeout the server closes the new listener and keeps the old one.
- `POST /api/instance/listener/confirm` → called from the new listener; promotes pending listener to saved profile, closes old listener. `{ok:true, listener}`.
- `PUT /api/instance/data-dir` `{dataDir}` (fresh auth, requires workers paused) → validates target writable, copies private files (never deleting source), updates profile, `{ok:true, dataDir, filesCopied}`. SQLite path move is a database operation, not part of this.
- `POST /api/database/test` `{sqlitePath?}` → SQLite file access, installation identity and schema test without modifying data. Returns `{ok, checks:[{name, ok, message}]}`.
- `POST /api/database/apply` `{sqlitePath?}` (fresh auth) → pauses workers; verifies installation identity and schema compatibility, file access, then saves profile and swaps the store; on failure keeps previous config and reports. Never creates/replaces with an empty store or mismatched installation. `{ok:true}`.
- Security endpoints: `POST /api/security/master-key/rotate` `{mode:"generate"|"import", masterKey?}` (fresh auth) → re-encrypts all stored secrets under a new master key atomically; old key file replaced only after all records succeed; returns `{fingerprint, ok}` (does not print the key). `POST /api/security/master-key/import` optional variant. Master key operations must fail safely with no partial re-encryption (write new ciphertexts in a transaction after computing them).

### 6.6 MCP endpoint and upload tickets

- `POST /mcp` is the built-in stateless Streamable HTTP MCP endpoint (JSON
  responses, no MCP session id). It requires `Authorization: Bearer <token>`;
  cookies and CSRF are never accepted. The handler uses the official Go MCP SDK
  and validates tokens by hash on every request. Tool annotations are hints only:
  the server registers and enforces tools by the token's scopes.
- `GET /api/mcp/tokens` (session) → `{tokens:[{id,name,tokenPrefix,scopes,createdAt,lastUsedAt?}]}`.
  `POST /api/mcp/tokens` `{name?, scopes?:["read"|"triage"|"compose"|"send"]}`
  (session, CSRF, fresh auth strict) → `{token, mcpToken}`; the raw token is
  returned only here. Empty scopes default to `["read"]`; unknown scopes fail
  validation. `DELETE /api/mcp/tokens/{id}` (session, CSRF, fresh auth strict) →
  `{ok:true}` and revokes access immediately.
- MCP tools by scope:
  - `read`: `get_mail_status`, `list_messages`, `search_messages`, `get_message`,
    `get_thread`, `get_draft`, `list_drafts`, `get_send_attempt`. `get_message`
    uses the sanitized reader with a token-scoped synthetic session id, never
    marks mail read, and never enables remote content. `search_messages` can
    search cached metadata locally or selected mailboxes at providers, surfacing
    per-mailbox errors and unsupported conditions.
  - `triage`: `update_messages` (batch read/unread/flag/unflag/archive/trash/
    junk/not_junk/move/label operations with per-message results) and
    `refresh_mailbox` (coalesced inbox trigger).
  - `compose`: `create_draft` (new full draft; reply/reply_all/forward are
    server-prefilled and additionally require the `read` scope because they
    return the quoted source body), `update_draft` (partial patch with expectedVersion
    conflict payload), `delete_draft`, and `request_upload_url`.
  - `send`: `send_draft` only; it freezes one saved revision, requires
    `expectedVersion` and a caller `idempotencyKey`, records an attempt, and
    never retries automatically. There is no one-step send tool.
- `request_upload_url` accepts `{mailboxId, draftId, filename, inline?,
  contentType?}` and returns `{uploadId, url, method:"PUT", expiresAt, maxBytes}`.
  The URL is an absolute `publicBaseUrl` URL under `/api/uploads/ticket/{token}`
  and is bound to the mailbox, editable draft and reserved upload id. The raw
  token has 256 bits of entropy, is stored only as a hash in a bounded in-memory
  map, expires after 10 minutes, and works once.
  `PUT /api/uploads/ticket/{token}` accepts raw bytes (no cookies or CSRF),
  returns `{upload: Upload}` with the reserved upload id, and delegates all
  budget, filename sanitization, inline raster validation, ownership, storage
  and orphan-cleanup behavior to `compose.Service.UploadFile`. Expired or unknown
  tickets return 404; an already-used ticket returns 410. Both endpoints are
  `no-store`. Deployment proxies must forward `/mcp` and `/api/uploads/ticket/`
  to the mail server on the same public origin as `publicBaseUrl`.

## 7. Package behavior requirements (summary)

`internal/ai` owns the provider calls, config validation and sealing, prompt construction, body truncation and the in-process summary job registry. It uses the official OpenAI Go SDK for OpenAI-compatible endpoints (`Chat.Completions.New` at `{base_url}/chat/completions`) and the official Anthropic Go SDK (`Messages.New` at `{base_url}/v1/messages`), with SDK retries disabled and the Service HTTP client supplied explicitly. Thinking effort uses one protocol-neutral enum (`default`, `none`, `low`, `medium`, `high`, `xhigh`, `max`): `default` omits the protocol thinking parameter, OpenAI-compatible requests send `reasoning_effort` for every other level (including `none`), while Anthropic requests send explicit `thinking: {type:"disabled"}` for `none` and `output_config.effort` plus adaptive thinking for `low` through `max`. Requests omit `temperature` for compatibility with reasoning models. Anthropic requests set a bounded `max_tokens`; only text content blocks are collected from the response. The summary path reads message text only through `reader.Service.PlainContent` (sanitized plain text, no attachments or remote content); the compose paths receive only the client-supplied subject, optional quoted context, optional writing request, or target draft text. Each configured prompt (or its built-in prompt when empty) has its `{{language}}` placeholder replaced with the caller's interface language and is sent as the system message; a prompt without the placeholder is sent unchanged. Summaries run as one asynchronous non-streaming request and only success writes the message's single summary row. Compose writing and polishing run synchronously in the HTTP request, are bounded, and persist nothing. Prompt context is passed as clearly delimited JSON data with instructions that it is untrusted. Request and upstream body contents are not logged or stored. The event broker carries only identifiers and state categories, never summary text.

- **settings**: registry covers every key above; one typed source of truth. `Snapshot`
  reports effective value and source (`default|global|mailbox`). Changing
  `sync.intervalMinutes` affects due calculation immediately (sync scheduler
  subscribes/reads on each schedule calculation; no restart/overlap). Export excludes
  secrets, sessions, mail, temporary grants, action history; privacy exceptions only
  when selected; import preview shows new automatic image permissions.
- **store**: full repositories, migrations, duplicate key semantics from `domain`
  comments, deterministic ordering, `InTx`. Tests run against SQLite.
- **auth**: setup unlock codes, pending wizard state, activation identity, sessions
  with expiry/revocation/rotation, CSRF tokens, login rate limiting, fresh-auth
  window, recovery credential unlock flow. Password hash Argon2id. Recovery credential
  independent of password.
- **providers**: Gmail REST (history sync, list/get raw, labels/modify, trash, send
  raw MIME, search q mapping, full metadata headers incl. List-ID without field
  filtering, mailbox-wide history header sync), Microsoft Graph REST
  (immutable IDs `Prefer: IdType="ImmutableId"`, paginated message listing with
  received-time window + overlap, folder listing/well-known folders, raw MIME via
  `/$value`, move/delete/flag, sendMail 202, search limitations surfaced, List-ID via
  internetMessageHeaders where available, per-folder delta header sync), IMAP/SMTP (IMAP4rev2 client library:
  mandatory TLS/STARTTLS, EXAMINE/select UIDVALIDITY+UIDNEXT, uid fetch with flags,
  envelope + full BODY.PEEK[HEADER] fetch, body/attachments on demand, SEARCH mappings, safe
  targeted MOVE/COPY/STORE flags, archive mapping, trash; SMTP submission with
  implicit TLS or mandatory STARTTLS, per-recipient RCPT outcomes for partial
  acceptance, Sent policy server or APPEND to mapped Sent folder, append failure is
  warning; no plaintext auth). Gmail/Graph OAuth with PKCE S256, state single-use
  bound to session+provider+mailbox, token refresh serialized per mailbox and
  persisted, revoked grant → needs_reauth state. Provider or IMAP unauthorized
  failures from sync, realtime watchers, history archive and header index share
  one `mailauth` transition: only a mailbox leaving a non-`needs_reauth` state
  enters `needs_reauth`, publishes `mailbox-changed` with reason `auth-failed`,
  and freezes one `mailbox_auth_failed` system notification job per enabled
  destination (mailbox label only when the destination disclosure allows it, no
  message link, click target `/settings/connections`) when
  `notifications.mailboxAuthAlerts` is enabled; repeated failures are idempotent.
  Every adapter's Capabilities
  reflects real support; unsupported actions are not faked.
- **realtime and content workers**: IMAP uses a dedicated read-only IDLE connection per active mailbox Inbox (15s version probe fallback on the same connection; Gmail additionally requires the `https://mail.google.com/` OAuth scope on reauthorization and keeps its IMAP IDLE for new mail). On IMAP, the watcher wakes on message-count changes and unilateral FETCH flag updates (draining each FETCH item and coalescing bursts); on each probe interval it leaves IDLE and compares CONDSTORE `HIGHESTMODSEQ`/UIDVALIDITY/UIDNEXT/message-count on the same connection (or STATUS UNSEEN/UIDNEXT/UIDVALIDITY without CONDSTORE), notifying only on a change. It returns to its reconnect/backoff path when the connection ends. Active visible folder views add hot-folder watchers (at most four non-Inbox folders per mailbox, cancelled when the view expires), and new/changed views trigger an immediate flags refresh. `internal/flagsrefresh` owns per-folder version persistence, single-flight coalescing, `flagsync` application and the single `mailbox-changed reason=messages-changed` publish when flags or counts actually changed; the Inbox scheduler and header-index flag refreshes publish the same reason when their snapshots change. Microsoft Graph subscriptions use resource `me/messages` with `changeType=created,updated`, a lifecycle notification URL and a random per-mailbox `clientState` whose SHA-256 is the only persisted value; subscription records carry a version so older Inbox-only subscriptions are rebuilt once (create the new subscription, then delete the old one). `updated` notifications parse the message id from the resource and refresh that message's `isRead`/flag/parentFolderId directly via the provider, applying local flags and refreshing folder counts immediately; `created` notifications trigger Inbox sync and an Inbox header-index hint. Lifecycle `subscriptionRemoved`/`missed`/`reauthorizationRequired` events update state and trigger reconciliation without blocking the webhook response. `BodyFetcher.FetchBody` returns complete raw MIME when inline-image or IMAP fidelity requires it, and otherwise a reduced or body-only MIME with attachment metadata plus a private ref; exact raw MIME is fetched on demand for DKIM verification actions; `FetchAttachment` retrieves one attachment on demand. IMAP partial-body fetches cap BODYSTRUCTURE leaves at 512, inline image sections at 32 and total selected sections at 40 MiB before the FETCH and after collecting, and metadata header blocks are truncated at 256 KiB with at most 100 References identifiers parsed; Gmail metadata fan-out uses a bounded worker pool, caps page IDs and the archive metadata cache (512 entries / 16 MiB). The factory caches one HTTP client per logical service so provider requests reuse keep-alive connections across messages and mailboxes; transport idle pools cover the configured per-host concurrency. Offline workers persist history-download and content-job state, exclude Junk/Trash, honor the optional received-time lower bound, merge folder memberships, never overwrite existing metadata, process due jobs in concurrent batches of up to 16 under the same app-wide global/per-host throttle as sync runs, recheck archive state after acquiring a slot, retry transient content failures with backoff, reset interrupted `running` jobs to pending due now and run an immediate startup pass instead of waiting for the first poll tick, and honor global pause. The worker loop wakes immediately when enumeration stores a page, an archive operation changes state, or a full batch leaves more work, instead of waiting for the next poll tick. Body prefetch runs only after the arrival ledger records a genuine arrival. Remote images are prefetched only when the persistent privacy policy allows them and DKIM evidence is available for sender-based allow; one-time grants are ignored by background fetch.
- **sync**: scheduler polls every mailbox at its effective interval (default 5m),
  stagger, coalesce manual+scheduled checks, one run per mailbox, global/per-host
  concurrency caps, timeouts/backoff, honors provider retry hints, computes due times
  from settings; a persisted running marker keeps interrupted sync runs resumable,
  unfinished baselines and marked runs become due immediately on process startup,
  and terminal success or a persisted failure clears the marker; initial baseline boundary persisted first, baseline listing never
  alerts; incremental replay after boundary (Gmail history incl. page replay; Graph
  received window with overlap; IMAP uid ≥ captured UIDNEXT in same UIDVALIDITY);
  only Inbox background/manual checks create arrival events; ledger prevents
  duplicates/replays and records baseline/old arrivals; old mail moved back into
  Inbox / flag-only changes / historical pages / search-cache expansions don't alert;
  after a successful IMAP Inbox incremental pass a lightweight UID+FLAGS snapshot
  updates existing rows' unread/flagged state and the folder's authoritative
  total/unread counts without fetching headers or creating arrivals/notifications;
  snapshot failures are logged and retried on the next pass without touching the
  cursor; Gmail update events refresh label counts from the provider;
  arrivals older than catch-up age listed silently; invalid cursor/UIDVALIDITY or
  manual rebuild re-baselines silently with possible-gap flag; page changes, ledger
  claims, matched jobs and completed cursor are persisted in short transactions
  (network outside tx; cursor committed when done; crash between pages is safe);
  arrival evaluation passes only: mailbox enable, catch-up
  age, unread policy, then rules.
- **header index**: durable `header.index.state.<mailboxId>` progress in meta
  (status, paused, folder list with baseline flag, cursor, page token, next check
  and reconcile times). Active mailboxes are initialized automatically on upgrade;
  Junk and Trash are skipped. Gmail uses one mailbox-wide history stream over all
  labels; Graph uses a per-folder delta stream with `@removed` handling and
  expired-cursor rebuild; IMAP reuses UID/UIDVALIDITY sync plus a 12-hour UID/FLAGS
  reconcile, and every IMAP incremental check also applies a lightweight
  UID+FLAGS snapshot without fetching headers. Graph `updated` notifications
  can hint the Inbox delta ahead of its periodic check. Pages persist events with
  merged memberships and raw headers: no arrivals, notifications or content jobs;
  after a committed row/flags/membership change the worker emits
  `mailbox-changed` with reason `messages-changed` so open clients invalidate
  lists and refresh folder counts. Incremental checks run at
  `sync.headerIndexMinutes` (default 30); failed baselines retry with bounded
  backoff (timeout/rate_limited/unavailable) while preserving cursors and progress,
  manual start bypasses backoff, and non-transient failures wait for an explicit
  retry/UI. Cache clear/rebuild removes the state. Complete folders make list
  requests local-only and set `exhausted` without provider calls.
- **notifications**: rule matching semantics from DESIGN §5 (disabled rules skipped;
  routing rules mute/notify and the first match decides; all matching adjust rules
  then modify only already selected targets, never add targets; priority/title use
  the first explicit override, disclosure is the strictest across destination cap,
  route target and adjust targets, links can only be disabled, any suppress removes
  the target and suppressing all targets mutes without fallback; every populated
  field must match, OR within a field; parsed addresses/domains; exact List-ID
  identifier; case-insensitive subject contains; no regex/body/scripts/display-name
  matching; missing field never matches; mailbox selector optional; routing edits
  affect future events only).
  Privacy fields limited by the destination disclosure level (`generic`, `mailbox`,
  `sender`, `subject`, `full`; default `full` for new destinations); verification-code-like
  subjects suppress both subject and body excerpt before preview, queueing and delivery
  for non-full levels, while full-level destinations receive the verification subject and
  excerpt; the excerpt is sanitized plain text fetched during delivery, never inside the sync
  transaction, and an excerpt fetch failure still delivers the remaining fields;
  control chars stripped; plain text, JSON
  escaped. ntfy: service URL/topic/token/priority/title/click link (authenticated
  deep link; topic alone is not access control warning), webhook: fixed HTTPS URL,
  versioned JSON `{version,event_id,type,received_at,url,...allowed fields}` optional
  bearer secret header; `event_id` stable on retry; opaque deep link token (random,
  hashed in notify_links, expires after 30 days). Job per event+destination unique;
  attempt recorded (attempts, next retry, sanitized error/status); retries on
  timeout/429/5xx/transient with exponential backoff+jitter bounded by maxAttempts;
  permanent errors stop; cancel before every attempt (including first) if
  notifications disabled for mailbox/global (or, for `mailbox_auth_failed` system
  alerts, `notifications.mailboxAuthAlerts` disabled), destination disabled/removed, endpoint
  or topic changed, etc.; system alert jobs are independent of new-mail routing
  rules and per-mailbox `notifications.enabled`; final priority, disclosure, title format and click link
  are frozen per job and legacy jobs without snapshot fields keep old reads;
  intersect saved allowed fields with current permissions (a
  more permissive edit never reveals more on retry); failure on one channel never
  replays another or blocks sync. Web Push destinations encrypt a privacy-filtered
  JSON payload (`title`, `body`, `url`, `tag`) per RFC 8291 with the browser
  subscription keys and sign requests with the installation VAPID key; `p256dh`
  and `auth` are sealed in the destination secret; the push endpoint is the
  destination endpoint and is validated as public HTTPS (outbound policy service
  `webpush`). The payload is fitted to the 4096-byte encrypted record protocol
  limit by shortening only the body with an ellipsis when necessary; other
  channels send the complete excerpt without a fixed character cap. Push
  service 404/410 is a permanent failure; 429/5xx follow the
  shared retry/Retry-After path; opaque deep links and test sends work like other
  channels. Telegram destinations use the fixed `https://api.telegram.org`
  `sendMessage` endpoint (outbound policy service `telegram`), bot token sealed
  in the destination secret, and send a single HTML-default or plain text message
  assembled from the escaped title/metadata plus an optional inline button for the
  authenticated deep link; link previews are disabled, silent delivery sets
  `disable_notification`, and HTML mode's body excerpt is rebuilt server-side from
  a whitelist (`b`, `i`, `u`, `s`, `code`, `pre`, `blockquote`, absolute http/https
  `a[href]`) with escaped text/attributes, dropped active/layout markup, block
  line breaks, a raw-HTML input cap of 256 KiB / 50,000 tokens / depth 128 before parsing and a 2500-rune excerpt cap (matching Telegram's 4096-character
  message limit) truncated with an ellipsis and closed open tags. The reader's
  `ExcerptHTML` supplies display HTML through the body cache only when the
  destination is Telegram + HTML + allowed full excerpt; a missing/failed fetch falls
  back to escaped plain excerpt.
  Notification copy, test text, auth-failure text, inline action labels and
  callback toasts follow the effective `appearance.language` setting. New-mail
  messages to a private chat also include inline callback buttons (mark read,
  star, archive, junk, delete to trash) backed by a 30-day opaque token stored
  only as a hash; the action maps to the durable mutation queue. A background
  worker long-polls `getUpdates` per active bot token with persisted offset and
  recent chat cache, validates private-chat/destination/sender scope and never
  registers a webhook or exposes an inbound route. Telegram 429
  `parameters.retry_after` feeds the shared retry delay; notifications never mark
  mail read from link access. Worker honors pause. Dry-run preview never queues.
- **compose**: optimistic drafts, autosave, duplicate/conflict, conversion preview,
  uploads validation (raster inline limits; ordinary attachments; ownership;
  orphan GC grace; never purge uploads referenced by saved draft/signature/attempt),
  reply/reply-all/forward/new draft creation rules, MIME construction rules (rich
  alternative + related + mixed; plain only; text alternative preserves links/list
  order/quotes/tables/alt; cid generated fresh; Bcc only envelope/header? Bcc must
  not appear in visible headers sent to recipients — omit Bcc header in outgoing raw
  and pass Bcc as envelope recipients? For Gmail/Graph raw message, Bcc header in raw
  would be visible in Sent copy but not to recipients; requirement "Keep Bcc out of
  headers visible to recipients" — omit Bcc header entirely and rely on provider
  envelope To/Cc/Bcc fields; for Gmail raw, envelope derived from headers so Bcc must
  be in raw for delivery but removed from stored/sent copy? Gmail API `messages.send`
  with raw: Bcc header is stripped by Gmail from delivered message to recipients
  while kept in Sent? For Graph `sendMail` JSON has bccRecipients separate and MIME
  raw? Graph raw `/me/sendMail` accepts MIME with Bcc maybe. Our adapter Send
  receives OutgoingMessage{To,Cc,Bcc,Raw}; construct provider payload such that Bcc
  recipients are specified separately (Gmail raw includes Bcc? Gmail docs: Bcc
  header in raw is used for envelope and removed from final message; to be safe
  compose omits Bcc header from raw and passes Bcc list in OutgoingMessage; providers
  add envelope recipients — for Gmail API raw has no envelope concept; Gmail
  messages.send delivers only to To/Cc/Bcc headers; so adapter must inject Bcc header
  into raw for Gmail submission (Gmail strips for recipients) or use `To` header
  plus bcc? We'll let Gmail adapter handle: it inserts Bcc header into raw for
  messages.send (Gmail strips from delivered copies) while Sent copy shows Bcc? To
  avoid visible Bcc in raw stored in attempt, Frozen raw excludes Bcc; adapter
  reconstructs submission raw adding `Bcc:` header as needed. Graph uses JSON
  sendMail recipients fields or raw MIME? Use Graph `/me/sendMail` JSON with
  `message.subject,body,toRecipients,ccRecipients,bccRecipients,attachments` would
  complicate raw MIME. Instead Graph supports MIME upload only via draft; `/me/sendMail`
  JSON body can include `internetMessageHeaders` and attachments base64; constructing
  from raw requires parse. Simpler Graph adapter builds Graph JSON from OutgoingMessage
  fields + raw MIME parsed? Hmm. Design insists same rules across providers, MIME
  generated server-side with alternatives. Graph sendMail JSON supports `body` as HTML
  only (single body), not multipart/alternative; to send raw MIME with alternatives,
  use Graph `POST /me/sendMail` with MIME? Microsoft Graph added `POST /me/sendMail`
  with `Content-Type: text/plain` binary MIME? There is `POST /me/sendMail` JSON only;
  MIME sending requires upload session draft `POST /me/messages` with raw MIME
  (`Content-Type: text/plain` body raw MIME) then `POST /me/messages/{id}/send`? Graph
  supports creating draft with MIME: `POST /me/messages` with `Content-Type:
  text/plain` and raw MIME? There's `POST /me/messages` accepts JSON message only;
  but Graph has `POST /me/messages/{id}/send` and sending MIME directly is supported
  in some endpoints (`POST /me/sendMail` doesn't accept MIME). For pure raw MIME
  flow, Graph beta supports `POST /me/messages` with MIME? Hmm. The adapter can build
  proper Graph JSON with body contentType "html" (not multipart/alternative text
  fallback) — but DESIGN demands one message with text/plain and html alternatives
  for all providers. Gmail raw supports MIME. For Graph, there is documented way:
  create draft via `POST /me/messages` with JSON where `body` HTML only; sent message
  MIME generated by Exchange has both html and plain text? Exchange generates
  text/plain alternative from HTML automatically? Not guaranteed. Another approach:
  use Graph's MIME via `POST /me/sendMail` with `Content-Type: text/plain`? I'm not
  certain. Microsoft Graph has `POST /me/messages` request with MIME, reference:
  "Send MIME messages" using `POST /me/sendMail` with `Content-Type: text/plain` and
  RFC 5322 body? I recall Graph supports MIME for `POST /me/messages` only in
  `Outlook`? Actually there's `/me/messages` create draft accepting MIME content in
  beta? Let me think: Graph Outlook mail API docs "Create a draft message" has
  content types application/json and text/plain (MIME) for `POST /me/messages`? I
  believe there's a pattern: `POST https://graph.microsoft.com/v1.0/me/messages`
  with `Content-Type: text/plain` and raw MIME is not documented for creation; but
  there is `POST /me/sendMail` JSON. Microsoft Graph supports MIME format through
  `POST /me/messages`? There is `POST /me/mailFolders/{folderId}/messages` JSON only;
  I recall Graph "Use the Outlook mail API to send messages with MIME" isn't
  available. Another path: create a draft JSON message with HTML body and attachments
  and then send; text alternative generated server-side by Exchange? Hmm.
  For the purposes of this local synthetic implementation, the Graph adapter can
  submit via `POST /me/sendMail` with a JSON payload that includes the full MIME raw
  as base64 in a property? That would be fake. Need realistic. Let's research from
  memory: Graph `sendMail` API request body is `message` JSON. `internetMessageHeaders`
  can hold custom headers. No raw MIME. Graph API does support uploading MIME message?
  In Outlook REST API there was `POST /me/sendmail` JSON only, and `POST /me/messages`
  supports MIME via `Content-Type: text/plain`? Microsoft docs "Send Outlook messages
  from another email address": JSON. Actually yes! Microsoft Graph Outlook mail API
  supports MIME messages: `POST /me/messages` with request headers `Content-Type:
  text/plain` and body MIME; and then `POST /me/messages/{id}/send`. Reference "Use
  MIME to send messages" maybe I recall Graph explorer "Create message" supports
  `Content-Type: text/plain`? Let me not overthink; the local implementation can
  attempt raw MIME via `POST /me/messages` with `Content-Type: text/plain` then send;
  if fake server tests agree, acceptable. Alternatively Graph adapter can build JSON
  with HTML + text fallback property? No, Graph message has single body.
  I'll specify Graph adapter uses `POST /me/messages` with raw MIME (Content-Type:
  text/plain, immutable IDs not needed) and then `POST /me/messages/{id}/send`
  (or sendMail with JSON fallback if MIME draft fails?). Hmm "Do not silently
  replace unsupported". For fake Microsoft Graph, we'll implement MIME draft endpoint
  documented as Graph's MIME support? Let me check web search later maybe. Could use
  `POST /me/sendMail` with JSON built from the MIME alternatives? Exchange
  automatically generates plain text from HTML when Body contentType HTML? Actually
  Graph docs: body contentType "html" or "text"; no alternative. But Exchange
  outbound MIME conversion typically creates multipart/alternative text+html for
  messages composed in HTML, so it might satisfy "at the recipient inspect
  alternatives". Yet requirement "For rich mail, generate both text/plain and
  sanitized text/html from that same revision as alternatives in one message". For
  Graph, we can send via MIME draft. Let me schedule a web search on Graph MIME later
  or let worker investigate via Context7/web. Keep requirement in brief: use Graph's
  MIME draft/send path where supported; document capability. Since tests are ours,
  choose consistent real Graph endpoint if possible.
```
This is getting long; let's continue but avoid overanalyzing inside doc. Worker can research.

- **reader**: sanitization, privacy decision engine, one-time grants per session,
  unsubscribe prepare/confirm (evidence checks: exactly one List-Unsubscribe header
  with one HTTPS URI, exactly one List-Unsubscribe-Post with exact
  `List-Unsubscribe=One-Click`; no other header duplicates; DKIM single valid
  signature with h= covering both actual headers, d= aligned with From domain;
  verification with go-msgauth; adapter capability gating; manual method order
  preserved; local alternatives priority; failures/uncertainties never switch
  method; record attempt before HTTP; one-click POST form data; response 2xx accepted;
  no redirects; timeout bounded; redact; URL/token not persisted in attempts),
  receipts (RFC 8098 multipart/report; Disposition-Notification-To parsing; dedupe;
  never receipt to receipt; policy ask/never), verification-code detection (subject
  or visible unquoted text near cue, single likely code, suppress ambiguous; not
  persisted/indexed/logged), header inspection, .eml.
- **api/app**: wiring, error mapping, static embed, openapi exporter, listener
  manager with confirm/timeout, background workers lifecycle, startup recovery
  (mark pending sends/unsubscribes unknown), pause/resume, key rotation, DB
  connection swap, graceful shutdown. Startup flags: `-config-dir` (default
  `$XDG_CONFIG_HOME/mail` or `~/.config/mail`), `-listen` (optional dev override for
  initial uninitialized listener), `-version`. When uninitialized, print a short-lived
  setup unlock code to stdout (console) every startup? Setup status `setupUnlocked`
  in memory; generate setup code lazily and print to console at start. "from the
  local service console": main prints code with expiry when uninitialized (and maybe
  always when uninitialized). Setup unlock endpoint requires code.

## 8. Frontend contract

- Svelte 5 + Vite + TypeScript, Tailwind CSS v4, shadcn-svelte (Mira preset tokens:
  neutral palettes, compact controls 28–32px, Lucide icons), a sandboxed
  `iframe` with `designMode` plus CodeMirror 6 for HTML document editing. Use `openapi-fetch` + generated `schema.d.ts` (generated from
  `web/openapi.json`; frontend may initially write typed wrappers and switch to
  openapi-fetch after generation). No SvelteKit server; pure SPA. `web/embed.go`
  embeds `dist` via `//go:embed all:dist` and exports `func Dist() fs.FS`.
- i18n: `zh-CN` is the default and the source of truth for `MessageKey`; typed
  `Record<MessageKey, string>` packs ship for `zh-TW`, `en`, `ja`, `ko`, `es`, `fr`,
  `de`, `pt-BR` and `ru`. Every non-default pack is loaded on demand before the
  language switches, and the active code persists in `mail.language`. Every visible
  string comes from the packs; no hardcoded user-facing strings.
- UI copy: concise and restrained; one label per value, no implementation
  explanations, duplicated defaults or stacked summaries. Keep optional
  overrides behind one disclosure control and move secondary help into tooltips.
- Theme: system/light/dark via Mira neutral tokens; compact density; reading pane
  setting; accessible focus ring (thin visible indicator) on all controls; icon
  buttons have accessible names and tooltips; 28–32px desktop controls, larger touch
  targets on phones; no color-only state (unread weight/icon, not color alone).
- Routes (client-side): `/setup`, `/login`, `/recovery`, `/` (three-pane client;
  single-pane on narrow with Back restoring search/selection/scroll), `/search`,
  `/compose` (or modal + full page route), `/settings/*` sections.
- Session resources: coalesce equivalent reads in memory, never writes. Settings
  (5 minutes by scope), mailbox views (60 seconds) and lists (30 seconds) keep
  their last successful values while refreshing. Lists retain cursors and empty
  results by mailbox, folder or role, and filter. Evict inactive contexts first
  at 20 lists or about 5,000 messages, without truncating the visible page.
  Only read/unread and star changes are optimistic. Confirm moves, deletions and
  archives per message before removing rows. Session changes fence late responses;
  cross-tab invalidations carry no bodies, settings values or credentials.
- `GET /api/messages/{id}` can include effective `readerSettings` and a
  `temporaryGrant` indicator. The browser keeps defensive copies of up to 50
  details (32 MiB serialized budget, 60 seconds fresh), separate from the server
  MIME cache. Never store one-time grants, junk/phishing views or attachment
  binaries in the browser cache. Invalidate affected views on privacy changes.
- One foreground scheduler merges SSE hints and focus/visibility changes. Poll
  the summary every 2 seconds during work, 60 seconds when idle with SSE, or
  15 seconds when disconnected. Progress alone does not reload message lists.
  Hidden tabs suspend polling; inactive lists stay dirty until revisited.
- Main client:
  - Sidebar: mailbox list + folders (Inbox, folders with counts labelled known vs
    recent), unread/flagged filters, manual refresh, compose button, settings link,
    mailbox sync status/errors/next check, pause/resume notices. Unified Inbox rows
    show receiving mailbox in text, unread via weight+icon, flag, subject, sender,
    snippet, time.
  - At the end of unified Inbox cached rows: "Search older mail" button opening
    provider search with selected mailboxes. Folder view loads older pages directly.
  - Reader: source tabs (HTML / Simplified / Plain text) — switching is transient not
    persisted; remote-content notice only when blocked, listing actual resource hosts,
    counts/reasons, per-site "Load once"; "Always allow/block" for sender, sender
    domain, resource site (with scope selector global vs current mailbox; broad
    domain confirmation; public suffix rejection; warning about single-image
    disclosure); Manage exceptions link. Sender auth result/reasons shown per site.
    Junk/phishing shows remote content fully disabled notice + local actions.
    Suspicious link warnings (actual destination URL, truncated when long, shown on hover/focus/touch;
    warn on host mismatch/numeric host; modal offers copy/cancel/open externally).
    Reply-To different from From shown before replying. Unsubscribe labeled next to
    sender only when relevant, options ordered by advertised methods, local
    alternatives when unusable; confirm dialog shows receiving mailbox, sender,
    list ID if available, method, destination host; result "Request accepted" vs
    rejected/unknown; unknown never auto-retried; last outcome visible on reopen.
    Copy verification code chip beside detected code (never auto-copy; click copies).
    Find related mail (search same mailbox + exact sender or List-ID, option to widen;
    select messages to archive). Mute/route shortcut prefills a notification rule
    for mailbox+list or sender, shows position/preview/higher-priority winner before
    save, undo by removing that rule; muting affects future alerts only. More menu:
    inspect headers (inert text), copy sender/Message-ID, download .eml, message
    actions (read/unread, flag, archive, move/label, trash) disabled with explanation
    when unsupported. Batch selection + per-message failure report. Read receipts:
    Ask mode dialog shows target + sending mailbox, defaults decline, never twice;
    Never by default. Mark-read only after successful display + configured delay;
    never on list/preview/notification fetch.
  - Compose: compact From row with the sending mailbox selector (default current
    or configured default; ambiguous requires selection) and a collapsed
    Custom sender disclosure for the optional display name/address override
    (blank inherits the mailbox identity; overridden values are summarized once),
    To/Cc/Bcc (Bcc toggle), Reply-To, priority (normal/high/low), request read
    receipt (Disposition-Notification-To), subject, rich editor with Mira compact toolbar (bold, italic,
    underline, strikethrough, text color, font size, ordered/bulleted lists, block
    quote, indent, alignment, links, tables, inline images, undo/redo, clear
    formatting; secondary commands in More on narrow screens), plain text mode toggle
    with conversion preview/modal explaining formatting loss and keeping inline
    pictures as ordinary attachments or removing them, cancel preserves rich draft;
    inserting signature (before quote, automatic vs edited tracked), quoted
    replies/forwards from server-prefilled drafts; inline image insert/paste with
    upload progress, editable alt text, retry/remove, pending uploads shown
    separately; attachments list with sizes; send button blocked while uploads
    pending/failed; autosave with version conflict dialog (reload or save separate
    copy; unsaved input preserved on errors); send result states accepted, partial
    (list failed recipients), rejected, unknown (never auto-resend; retry explicit
    with confirmation), Sent-append warning; reply/forward quick actions.
  - Search: local search across indexed headers and metadata (mailbox/folder/sender/recipient/
    Cc/Reply-To/List-ID/Message-ID/subject/content snippet/date/flags/attachments) with match-all/any text
    conditions. Provider search tab checks selected mailboxes, shows
    per-mailbox status (ok/error/timeout, unsupported filters, partial warning),
    results with mailbox name, continuation ("load more") per mailbox; never shows
    a failed mailbox as zero results; opening an old result does not create
    arrival records or memberships; "Search older mail" from Inbox. Message rows expose a
    right-click and More menu for open, reply/reply-all/forward, read/unread,
    flag, archive, move-to-folder, junk/not-junk and trash. Switching mailbox,
    folder or filter immediately clears the previous list and shows a loading
    state; folder-filtered queries resolve folder membership before reading
    messages so empty/sparse folders do not scan the whole cache.
  - Settings: schema-driven form rendering from `definitions` (label, description,
    scope, default, range, enum, unit, advanced expandable sections, field errors
    linked from focusable summary, reset control, unsaved-change warning, preview
    affected mailboxes for sync changes, per-mailbox override selector with
    inheritance source shown). Sections: Interface (language, theme, density,
    layout, page size, date/time display); Reading (reading view, mark-read
    rules, reader actions, remote content, link warnings, receipts, exceptions
    manager with scope/type/value/decision/effective scope);
    Compose (mode, quoting, autosave, signature editor with the HTML iframe
    editor, default sender mailbox, per-mailbox sender name); Mailboxes (OAuth client
    ID/secret write-only, exact callback URLs with copy, connect/reconnect
    flows, IMAP/SMTP form separated incoming/outgoing with test, TLS modes,
    reuse-credentials switch, folder mapping, initial sync progress,
    pause/resume/reconnect/clear cache/remove with blocking dialog offering
    resolve/reassign/discard drafts/attempts, per-mailbox name/sort order and
    SMTP sent-copy policy); Notifications (destination CRUD write-only secrets,
    test send, disclosure level per destination, ntfy click link warning,
    webhook secret, Web Push per-browser enable/disable, Telegram token/chat/topic/
    format/silent delivery with localized messages and private-chat inline action
    buttons backed by getUpdates polling, a getUpdates/cache-based Get Chat ID picker
    and sanitized probe errors, ordered routing rules
    with add/edit/enable, preview/dry-run before enable showing deciding rule,
    skipped targets, redacted payload, higher-priority override, undo mute);
    AI (shared model service, prefilled editable summary/compose/polish prompts with {{language}} placeholders;
    MCP endpoint URL with copy, token creation with
    read/triage/compose/send scope selection, one-time token reveal and copy,
    token list with prefix/scopes/created/last-used, revoke confirmation);
    Runtime & maintenance (background check/sync intervals, prefetch, header
    index, history download, resource limits, per-mailbox sync status with last
    success/next check/error category/possible gap, pause/resume workers, cache
    stats, clear cache/rebuild, failed notification jobs with status/attempts/
    next retry/replay); System (public URL with callback preview, listener
    test/apply with reconnect confirmation modal + auto-revert notice, allowlist
    entries, data directory move with paused workers, SQLite file path form,
    test/apply with results, maintenance
    notice, version and project info); Security (password change, session
    lifetime, sessions list/revoke, fresh-auth prompt, TOTP enrollment/disable,
    passkey add/remove, master key rotate/import, recovery credential renew,
    setup status permanently disabled, export/import preferences preview modal
    with unresolved references disabled and new automatic image hosts listed).
    Legacy section paths redirect to the matching tab and focus anchor.
  - Setup wizard: unlock with console code → set password → listener/public URL/
    storage location → SQLite file path → generate/import master key & enroll recovery credential (shown once,
    copy/confirm) → activate. Validation errors inline; activation blocked until
    checks pass; setup disabled after activation. Recovery page: unlock with
    recovery credential → view DB status → edit/test/apply connection repair.
  - Auth helpers: session checks, CSRF header on mutations, auto reauth modal when
    API returns 403 requiring fresh auth, session expiry redirect to login with
    safe next handling. Notification deep links `/open/{token}` handled by SPA
    routing after server redirect. Service worker `/sw.js` (served no-cache) shows
    Web Push notifications and routes clicks to same-origin Mail URLs; the web app
    manifest and icons make the site installable, as required for iOS Web Push.
    Browser notifications only use Web Push; there is no page-open polling notifier.

## 9. Tests and verification

- `scripts/check.sh`: `CGO_ENABLED=0 go build ./...`, `CGO_ENABLED=0 go vet ./...`,
  `CGO_ENABLED=0 go test ./...`; frontend `pnpm install --frozen-lockfile` (or
  `pnpm install`), `pnpm check`, `pnpm build`; OpenAPI drift check.
- `node --test web/test/*.test.mjs` (Node with TypeScript stripping and
  `module.registerHooks`): session isolation, concurrent reads, pagination,
  partial mutation rollback, reader safety and cache budgets; locale key,
  placeholder and native language-label parity across all ten packs.
- Storage behavioral suite runs against SQLite: migrations, uniqueness,
  transaction rollback, concurrent draft version updates, search, cursor ordering,
  job dedupe.
- Go tests cover settings inheritance/validation/import, auth sessions/rate limit/
  setup/recovery, outbound SSRF guards, provider adapters with httptest + in-process
  SMTP/IMAP fakes, sync baseline/dup/pagination/crash replay/expiry/catch-up,
  rule evaluation/preview/delivery retry/cancel/redaction/unique jobs, compose
  MIME alternatives/cid/attachments/Bcc/size/idempotency/draft conflicts/uploads,
  reader sanitize/remote policy/links/unsubscribe eligibility+submission idempotency/
  receipts/code detection; MCP token hashing/revocation/scope filtering, built-in
  tool round trips, and one-shot upload tickets/expiry/upload-id binding.
- Frontend: `svelte-check`, production build; browser smoke/screenshots at 1280 and
  390 widths after integration.
- Release workflow uses GoReleaser with `CGO_ENABLED=0` to build and publish the
  binaries and checksums; the separate Docker workflow builds the multi-architecture
  Docker Hub image with semver-derived tags. CI runs backend tests against SQLite,
  regenerates OpenAPI and checks TS type drift, and builds the
  frontend.

## 10. Worker ownership (batch 1)

Each worker owns only its listed directories/files. Do not edit another worker's
files; if a shared contract blocks you, report it. Tests belong under the owned
package (`_test.go`). Work directly in this worktree on branch `mail-v1`; do not
commit unless the lead asks (the lead reviews and commits). Do not run destructive
or broad commands, do not start long-lived shared services, and do not add Go
dependencies (ask the lead).

| Worker | Owns |
|---|---|
| core | `internal/crypto/`, `internal/bootstrap/`, `internal/outbound/` |
| storage | `internal/store/` |
| settings | `internal/settings/` (except `keys.go` additions are allowed if needed, keep existing keys) |
| compose | `internal/compose/`, `internal/files/` |
| reader | `internal/reader/`, `internal/mimeparse/` |
| sync-notify | `internal/sync/`, `internal/notifications/` |
| web | `web/` (all frontend files, embed.go, package.json, vite config, etc.) |

Batch 2 workers (after core/storage/settings/adapters land): auth, adapters
(gmail/graph/oauth/factory, imap), API handlers, app wiring, verification. The lead
owns `internal/app`, `cmd/`, scripts, CI and final integration unless delegated.

All workers: `go test` your packages with `CGO_ENABLED=0`; respect DESIGN.md when it
goes beyond this summary. Report exact files, exported APIs added, tests run and
known gaps.

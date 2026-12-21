# Epistra

English | [简体中文](README.zh.md)

Epistra is a self-hosted, web-first personal webmail client for one owner with multiple mailboxes. It connects to Gmail, Outlook / Microsoft 365 and generic IMAP/SMTP accounts, runs as a single Go binary with the Svelte SPA embedded, and stores its data locally in SQLite (default) or PostgreSQL.

## Screenshots

| Unified inbox | Remote content controls |
| :---: | :---: |
| ![Unified inbox and reader](screenshots/inbox.png) | ![Remote content controls](screenshots/remote-content.png) |
| **Compose** | **Local search** |
| ![Compose](screenshots/compose.png) | ![Local search](screenshots/search.png) |
| **Notification routing** | **Connections and mailboxes** |
| ![Notification routing](screenshots/routing.png) | ![Connections and mailboxes](screenshots/connections.png) |

## Features

- **Multiple mailboxes** — Gmail and Microsoft Graph via OAuth, plus generic IMAP/SMTP, all in one unified inbox with per-mailbox folders, filters and conversation threads.
- **Local mail index** — complete message headers are stored for every folder except Junk and Trash, so message lists and conversation grouping keep working locally. Search indexed headers instantly, or switch to provider search for remote and full-text queries.
- **Privacy-first reader** — sanitized HTML, simplified HTML and plain text views. Remote content is blocked by default with per-site, sender, domain and mailbox exceptions; suspicious links are flagged; read receipts default to off; unsubscribe supports verified RFC 8058 one-click requests, HTTPS pages and prepared mailto drafts.
- **Compose and organize** — rich-text and plain-text modes, reply / reply all / forward, Cc/Bcc, attachments, inline images, signatures, autosaved server-side drafts across devices, and batch actions with per-message results. Sending is idempotent and never retries an uncertain submission automatically.
- **Background sync** — polls every 5 minutes by default with per-mailbox overrides, uses IMAP IDLE and provider push notifications where available, and falls back to polling. Choose whether to download mailbox history when connecting; new bodies and permitted images can be prefetched automatically.
- **Notifications** — ntfy, generic webhooks and Web Push, with ordered routing rules, message previews, per-destination disclosure limits, retries and delivery history.
- **Built-in MCP** — expose mail tools to MCP clients at `/mcp` with scoped bearer tokens (`read`, `triage`, `compose`, `send`).
- **Single-owner security** — local password with optional TOTP and passkeys, encrypted provider credentials, a separate master key and recovery credential, and web-managed settings for every option.

## Quick start

### Docker

Run with Docker Compose using [compose.yaml](compose.yaml):

```bash
docker compose up -d
docker compose logs epistra
```

Or run the published image directly:

```bash
docker run -d --name epistra -p 8080:8080 -v epistra-data:/data docker.io/nite07/epistra:latest
docker logs epistra
```

The first start prints a one-time setup code in the logs. Open `http://localhost:8080`, enter the code, and complete the setup wizard. The image runs as a non-root user (UID 65532) and keeps all data under `/data`; the named volume above is writable by that user. Keep the listener on `0.0.0.0:8080` when running this image so the published port stays reachable. Use an HTTPS public base URL for a real deployment.

### From source

Requires Go 1.27.5+, Node 22 and pnpm 10.

```bash
pnpm --dir web install --frozen-lockfile
pnpm --dir web build
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o epistra ./cmd/mail
./epistra -config-dir ./data/config -listen 127.0.0.1:8080
```

`-config-dir` stores the bootstrap profile and master key (defaults to the OS user config directory plus `mail`). `-listen` sets the initial listener for an uninitialized installation; after setup, the saved listener is used. `-version` prints the build version.

### Setup notes

- The setup wizard configures the local account, listener, public base URL, data directory, database engine, master key and recovery credential. SQLite is the default; PostgreSQL requires TLS (`verify-ca` or `verify-full`) and an existing database. The database engine is fixed once the installation is initialized.
- Public base URL must use HTTPS (except `http://localhost` for local testing). It is used for OAuth callbacks and Graph change notifications.
- **Gmail / Outlook OAuth:** in Settings → Connections and mailboxes, enter the OAuth client ID and secret created with your provider, using the callback URLs shown there (`/api/oauth/callback/gmail`, `/api/oauth/callback/outlook`). See [OAuth app setup](OAUTH.md) for the provider-side steps, including Gmail test users. Gmail push uses IMAP IDLE, so IMAP must be enabled in the Google account. Graph notifications require the public HTTPS URL; otherwise polling remains the fallback.
- **IMAP/SMTP:** configure incoming and outgoing servers separately, test them, and choose the Sent-copy policy where applicable.
- All configuration is available in the web UI; no settings files or environment variables are required.

## Development

```bash
./scripts/check.sh        # gofmt, Go build/vet/test, web check/build, OpenAPI drift
./scripts/test-pg.sh      # PostgreSQL storage suite via a temporary podman container
```

For frontend development, run the Go server on the port expected by Vite's proxy (`8787`) and start the Vite dev server:

```bash
go run ./cmd/mail -config-dir ./tmp/dev-config -listen 127.0.0.1:8787
pnpm --dir web dev
```

See [DESIGN.md](DESIGN.md) for product scope and behavior, [ARCHITECTURE.md](ARCHITECTURE.md) for package boundaries and API contracts, and [web/README.md](web/README.md) for the frontend.

## Repository

Source code and issues: https://git.nite07.com/nite/epistra

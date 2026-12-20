#!/usr/bin/env bash
# Run the shared storage suite against an ephemeral PostgreSQL container.
# Requires podman. Uses a random local port and always removes its own container.
set -euo pipefail
cd "$(dirname "$0")/.."
if ! command -v podman >/dev/null 2>&1; then
  echo "podman is required for the PostgreSQL suite" >&2
  exit 1
fi
PORT="$(python3 - <<'PY'
import socket
s = socket.socket(); s.bind(('127.0.0.1', 0)); print(s.getsockname()[1]); s.close()
PY
)"
NAME="mail-pg-test-$$"
PW="mailtest-$$"
cleanup() {
  podman stop -t 5 "$NAME" >/dev/null 2>&1 || true
  podman rm -f "$NAME" >/dev/null 2>&1 || true
}
trap cleanup EXIT
podman run -d --rm --name "$NAME" \
  -e POSTGRES_USER=mailtest -e POSTGRES_PASSWORD="$PW" -e POSTGRES_DB=mailtest \
  -p "127.0.0.1:${PORT}:5432" docker.io/library/postgres:16-alpine >/dev/null
for i in $(seq 1 60); do
  if podman exec "$NAME" pg_isready -U mailtest -d mailtest >/dev/null 2>&1; then break; fi
  sleep 1
done
if ! podman exec "$NAME" pg_isready -U mailtest -d mailtest >/dev/null 2>&1; then
  echo "PostgreSQL test container did not become ready" >&2
  podman logs "$NAME" >&2 || true
  exit 1
fi
export MAIL_TEST_PG_DSN="postgres://mailtest:${PW}@127.0.0.1:${PORT}/mailtest?sslmode=disable"
export CGO_ENABLED=0
go test ./internal/store/... -count=1 -v

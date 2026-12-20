#!/usr/bin/env bash
# Full local check: pure-Go backend build/vet/tests, frontend check/build and
# OpenAPI -> TypeScript drift. Set SKIP_WEB=1 to skip the frontend, or
# MAIL_TEST_PG_DSN to also run the PostgreSQL storage suite.
set -euo pipefail
cd "$(dirname "$0")/.."
export CGO_ENABLED=0

echo "== gofmt"
unformatted="$(find cmd internal -name '*.go' -print0 | xargs -0 gofmt -l)"
if [ -n "$unformatted" ]; then
  echo "$unformatted"
  echo "gofmt needed" >&2
  exit 1
fi

echo "== go build (CGO_ENABLED=0)"
go build ./...

echo "== go vet (CGO_ENABLED=0)"
go vet ./...

echo "== go test (CGO_ENABLED=0)"
go test ./...

if [ "${SKIP_WEB:-0}" != "1" ] && [ -f web/package.json ]; then
  echo "== web check/build"
  (cd web && pnpm install --frozen-lockfile && pnpm check && pnpm build)
  if [ -f cmd/openapi/main.go ]; then
    echo "== OpenAPI export + TypeScript types"
    mkdir -p web
    go run ./cmd/openapi > web/openapi.json
    (cd web && pnpm gen:api)
  fi
fi

if [ -d .git ]; then
  if ! git diff --quiet -- web/openapi.json web/src/lib/api/schema.d.ts 2>/dev/null; then
    echo "OpenAPI or generated TypeScript types are out of date" >&2
    exit 1
  fi
fi
echo "OK"

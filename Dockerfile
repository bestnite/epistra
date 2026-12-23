# syntax=docker/dockerfile:1
# Build the frontend on the native builder platform: the output is platform
# independent, and running Node/Vite under QEMU for the arm64 leg crashes with
# SIGILL (exit 132).
FROM --platform=$BUILDPLATFORM node:22-alpine AS web
WORKDIR /src/web
RUN corepack enable
COPY web/package.json web/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm build

FROM golang:1.27-alpine AS build
ARG VERSION=dev
WORKDIR /src
ENV CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/web/dist /src/web/dist
RUN go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/epistra ./cmd/mail

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/epistra /usr/local/bin/epistra
VOLUME ["/data"]
EXPOSE 8080
# Default to all interfaces so bridged port publishing works; appended flags
# override earlier ones, and a saved profile listener still wins after setup.
ENTRYPOINT ["/usr/local/bin/epistra", "-config-dir", "/data/config", "-listen", "0.0.0.0:8080"]

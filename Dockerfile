# syntax=docker/dockerfile:1
#
# Platform Core image: static binaries on a scratch base, non-root UID, no shell.
# Only Caddy publishes a port; Core listens on the internal network (FR-011).

FROM golang:1.26.11-alpine AS build
ARG VERSION=dev
ARG COMMIT=none
WORKDIR /src
ENV CGO_ENABLED=0 GOOS=linux
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -buildvcs=false \
        -ldflags "-s -w -X mcp-hosting/internal/platform/buildinfo.Version=${VERSION} -X mcp-hosting/internal/platform/buildinfo.Commit=${COMMIT}" \
        -o /out/hosting-server ./cmd/server \
 && go build -trimpath -buildvcs=false \
        -ldflags "-s -w -X mcp-hosting/internal/platform/buildinfo.Version=${VERSION} -X mcp-hosting/internal/platform/buildinfo.Commit=${COMMIT}" \
        -o /out/hosting ./cmd/cli \
 && mkdir -p /out/data

FROM scratch
LABEL org.opencontainers.image.title="MCP-native Hosting Core" \
      org.opencontainers.image.description="Self-hosted MCP-native site hosting platform (stage 001)" \
      org.opencontainers.image.licenses="AGPL-3.0-only"

COPY --from=build /src/LICENSE /src/NOTICE /src/LICENSE-APACHE-2.0 /licenses/
COPY --from=build /out/hosting-server /hosting-server
COPY --from=build /out/hosting /hosting
# The named volume inherits this directory's ownership, so the non-root process
# can write platform.sqlite without privileged initialization.
COPY --from=build --chown=65532:65532 /out/data /var/lib/mcp-hosting

USER 65532:65532
ENV DATA_DIR=/var/lib/mcp-hosting \
    HTTP_ADDR=0.0.0.0:8080 \
    OPERATOR_ADDR=127.0.0.1:9090 \
    ALLOW_NON_LOOPBACK_BIND=1

EXPOSE 8080
HEALTHCHECK --interval=5s --timeout=3s --start-period=5s --retries=20 \
    CMD ["/hosting", "healthcheck", "--url", "http://127.0.0.1:8080/readyz", "--host", "localhost"]

ENTRYPOINT ["/hosting-server"]

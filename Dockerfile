# syntax=docker/dockerfile:1

FROM golang:1.23-alpine AS gateway-builder
WORKDIR /src
COPY gateway/go.mod ./
RUN go mod download
COPY gateway/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /oc-gateway .

FROM ghcr.io/jasonxu114514/opencode2api:v1.4.5
USER root

# Install optional Tor fallback cleanly regardless of Alpine or Debian base
RUN if command -v apk >/dev/null 2>&1; then \
      apk add --no-cache ca-certificates tor; \
    elif command -v apt-get >/dev/null 2>&1; then \
      apt-get update && apt-get install -y --no-install-recommends ca-certificates tor && \
      rm -rf /var/lib/apt/lists/*; \
    fi

COPY --from=gateway-builder /oc-gateway /usr/local/bin/oc-gateway

ENV PORT=8080 \
    STATE_DIR=/var/lib/opencode2api \
    ENGINE_BIN=/usr/local/bin/docker-entrypoint \
    WARP_ACCEPT_TOS=1 \
    WARP_ENABLED=true \
    WARP_POOL_SIZE=6 \
    ENABLE_TOR=1

VOLUME ["/var/lib/opencode2api"]
EXPOSE 8080

HEALTHCHECK --interval=20s --timeout=5s --start-period=25s --retries=3 \
  CMD ["/usr/local/bin/oc-gateway", "--healthcheck"]

ENTRYPOINT ["/usr/local/bin/oc-gateway"]

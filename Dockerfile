# syntax=docker/dockerfile:1

FROM golang:1.23-alpine AS gateway-builder
WORKDIR /src
COPY gateway/go.mod ./
RUN go mod download
COPY gateway/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /oc-gateway .

FROM ghcr.io/jasonxu114514/opencode2api:v1.4.5 AS engine

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tor

COPY --from=engine /usr/local/bin/ /usr/local/bin/
COPY --from=engine /app/ /app/
COPY --from=gateway-builder /oc-gateway /usr/local/bin/oc-gateway

WORKDIR /app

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

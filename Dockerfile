FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder

WORKDIR /app

# Download dependencies first (layer cache)
COPY go.mod go.sum ./
RUN go mod download

# Multi-arch compilation
ARG TARGETOS TARGETARCH
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -ldflags="-s -w" -o /couchgraph ./cmd/couchgraph && \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -ldflags="-s -w" -o /couchgraph-server ./cmd/server

# ── Alpine variant (`--target alpine`, tags ending in -alpine) ─────────────
# The same binaries on Alpine, for hosts whose deploy needs a shell inside the image (Guara Cloud refuses distroless
# images with "deploy_init_no_shell"). Runs as a non-root user.
FROM alpine:3.22 AS alpine
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 couchgraph
COPY --from=builder /couchgraph /couchgraph
COPY --from=builder /couchgraph-server /couchgraph-server
USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["/couchgraph"]
CMD ["serve"]

# ── Final image (default target) ───────────────────────────────────────────
FROM gcr.io/distroless/static-debian12

COPY --from=builder /couchgraph /couchgraph
COPY --from=builder /couchgraph-server /couchgraph-server

EXPOSE 8080

ENTRYPOINT ["/couchgraph"]
CMD ["serve"]


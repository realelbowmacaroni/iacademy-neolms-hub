# syntax=docker/dockerfile:1

FROM golang:1.27-bookworm AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 go build \
    -trimpath \
    -ldflags="-s -w" \
    -o /out/neolms \
    ./cmd/neolms

FROM debian:bookworm-slim AS runtime

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        chromium \
        ca-certificates \
        tzdata \
        curl \
    && rm -rf /var/lib/apt/lists/*

RUN groupadd --system --gid 10001 neolms \
    && useradd --system --uid 10001 --gid neolms --home-dir /data --shell /usr/sbin/nologin neolms \
    && mkdir -p /data/pdfs \
    && chown -R neolms:neolms /data

COPY --from=builder /out/neolms /usr/local/bin/neolms

ENV TZ=Asia/Manila \
    HOME=/data \
    CHROMIUM_BIN=/usr/bin/chromium \
    HEADLESS=true \
    AUTH_FILE=/data/auth.json \
    PDF_DIR=/data/pdfs \
    HTTP_ADDR=0.0.0.0:3031

USER neolms
WORKDIR /data

EXPOSE 3031

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD ["curl", "-fsS", "http://127.0.0.1:3031/healthz"]

ENTRYPOINT ["/usr/local/bin/neolms"]
CMD ["serve"]

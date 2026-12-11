# Stage 1: Build pure Rust headless engine (kroma-engine)
FROM rust:1.90-bookworm AS engine-builder
WORKDIR /src/engine
COPY engine/Cargo.toml engine/Cargo.lock* ./
COPY engine/src ./src
RUN cargo build --release --locked 2>/dev/null || cargo build --release

# Stage 2: Build WebGL2 SolidJS darkroom frontend
FROM node:22-bookworm-slim AS web-builder
RUN corepack enable && corepack prepare pnpm@9.0.4 --activate
WORKDIR /src/web
COPY web/package.json web/pnpm-lock.yaml* ./
RUN pnpm install --frozen-lockfile 2>/dev/null || pnpm install
COPY web/ ./
RUN pnpm run build

# Stage 3: Build pure Go multi-tenant server & Harness (kromad)
FROM golang:1.24-bookworm AS server-builder
WORKDIR /src/server
COPY server/go.mod server/go.sum* ./
RUN go mod download
COPY server/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/kromad ./cmd/kromad

# Stage 4: Minimal production runtime
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata && rm -rf /var/lib/apt/lists/* \
    && useradd -m -u 10001 kroma
WORKDIR /app
COPY --from=engine-builder /src/engine/target/release/kroma-engine /app/bin/kroma-engine
COPY --from=server-builder /out/kromad /app/bin/kromad
COPY --from=web-builder /src/web/dist /app/web/dist
RUN mkdir -p /app/data && chown -R kroma:kroma /app
USER kroma

ENV APP_ENV=production \
    PUBLIC_LISTEN_ADDR=:8090 \
    OPS_LISTEN_ADDR=:18092 \
    DATA_DIR=/app/data \
    ENGINE_BIN=/app/bin/kroma-engine \
    WEB_DIST_DIR=/app/web/dist

EXPOSE 8090 18092
ENTRYPOINT ["/app/bin/kromad"]

ARG IMAGE_REGISTRY=docker.io/library

# Stage 1: Build pure Rust headless engine (kroma-engine)
FROM ${IMAGE_REGISTRY}/rust:1.90-bookworm AS engine-builder
ARG CARGO_MIRROR_URL=
WORKDIR /src/engine
COPY engine/Cargo.toml engine/Cargo.lock ./
COPY engine/src ./src
RUN if [ -n "$CARGO_MIRROR_URL" ]; then \
      mkdir -p /usr/local/cargo && \
      printf '[source.crates-io]\nreplace-with = "mirror"\n[source.mirror]\nregistry = "%s"\n' "$CARGO_MIRROR_URL" > /usr/local/cargo/config.toml; \
    fi && \
    cargo build --release --locked

# Stage 2: Build WebGL2 SolidJS darkroom frontend
FROM ${IMAGE_REGISTRY}/node:22-bookworm-slim AS web-builder
ARG NPM_REGISTRY=
WORKDIR /src/web
COPY web/package.json web/pnpm-lock.yaml ./
RUN if [ -n "$NPM_REGISTRY" ]; then npm config set registry "$NPM_REGISTRY"; fi && \
    npm install -g pnpm@9.0.4 && \
    if [ -n "$NPM_REGISTRY" ]; then pnpm config set registry "$NPM_REGISTRY"; fi && \
    pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm run build

# Stage 3: Build pure Go multi-tenant server & Harness (kromad)
FROM ${IMAGE_REGISTRY}/golang:1.24-bookworm AS server-builder
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /src/server
COPY server/go.mod server/go.sum* ./
RUN go mod download
COPY server/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/kromad ./cmd/kromad

# Stage 4: Minimal production runtime
FROM ${IMAGE_REGISTRY}/debian:bookworm-slim
ARG APT_MIRROR=
RUN if [ -n "$APT_MIRROR" ]; then \
      sed -i "s|http://deb.debian.org|${APT_MIRROR}|g; s|https://deb.debian.org|${APT_MIRROR}|g" /etc/apt/sources.list.d/debian.sources; \
    fi && \
    apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata && rm -rf /var/lib/apt/lists/* \
    && useradd -m -u 10001 kroma
WORKDIR /app
COPY --from=engine-builder /src/engine/target/release/kroma-engine /app/bin/kroma-engine
COPY --from=server-builder /out/kromad /app/bin/kromad
COPY --from=web-builder /src/web/dist /app/web/dist
RUN mkdir -p /app/data && chown -R kroma:kroma /app/data
USER kroma

ENV APP_ENV=production \
    PUBLIC_LISTEN_ADDR=:8090 \
    OPS_LISTEN_ADDR=:18092 \
    DATA_DIR=/app/data \
    ENGINE_BIN=/app/bin/kroma-engine \
    WEB_DIST_DIR=/app/web/dist

EXPOSE 8090 18092
ENTRYPOINT ["/app/bin/kromad"]

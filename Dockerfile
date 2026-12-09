# syntax=docker/dockerfile:1

# ---- builder: static Go binary ----
FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/kagent-claude-code ./cmd/kagent-claude-code

# ---- claude: native CLI via the official installer, pinned ----
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS claude
# Same pin as claude-code-wrapper; bump both deliberately.
ARG CLAUDE_CODE_VERSION=2.1.323
RUN apt-get update && apt-get install -y --no-install-recommends bash curl ca-certificates \
 && rm -rf /var/lib/apt/lists/*
RUN curl -fsSL https://claude.ai/install.sh | bash -s "${CLAUDE_CODE_VERSION}" \
 && cp -L /root/.local/bin/claude /usr/local/bin/claude

# ---- runtime ----
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends bash ca-certificates ripgrep \
 && rm -rf /var/lib/apt/lists/*
COPY --from=claude /usr/local/bin/claude /usr/local/bin/claude
COPY --from=builder /out/kagent-claude-code /usr/local/bin/kagent-claude-code
COPY entrypoint.sh /usr/local/bin/entrypoint.sh

# kagent 1.x requires gRPC on :80 and containerd/k8s do not lower the unprivileged-port sysctl, so
# the non-root binary gets cap_net_bind_service as a file capability. libcap2-bin is build-only.
RUN apt-get update && apt-get install -y --no-install-recommends libcap2-bin \
 && setcap cap_net_bind_service=+ep /usr/local/bin/kagent-claude-code \
 && apt-get purge -y --auto-remove libcap2-bin \
 && rm -rf /var/lib/apt/lists/*

# uid 1000: claude refuses bypassPermissions as root. /data is the only dir kagent keeps across
# Actor resume; /config receives the bootstrap bundle.
RUN groupadd --gid 1000 agent \
 && useradd --uid 1000 --gid 1000 --home-dir /data --shell /bin/bash agent \
 && mkdir -p /data/claude /data/workspace /config \
 && chown -R agent:agent /data /config

ENV HOME=/data \
    CLAUDE_CONFIG_DIR=/data/claude \
    DISABLE_AUTOUPDATER=1 \
    USE_BUILTIN_RIPGREP=0
USER 1000:1000
WORKDIR /data/workspace
EXPOSE 80 8081
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]

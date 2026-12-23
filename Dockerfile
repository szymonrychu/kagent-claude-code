# syntax=docker/dockerfile:1

# renovate: release=jdx/mise
ARG MISE_VERSION=v2026.12.8
# renovate: release=cli/cli
ARG GH_VERSION=2.107.0
# renovate: gitlab-release=gitlab-org/cli
ARG GLAB_VERSION=1.139.0

# ---- builder: static Go binary ----
FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/kagent-claude ./cmd/kagent-claude

# ---- runtime: kagent's built-in Claude harness image (alpine, musl, uid 65532, /data layout) ----
FROM ghcr.io/kagent-dev/kagent/claude-harness:1.0.2@sha256:d1a289d3d376714839933ace309667fb071f1bf1b81a205b8f10caa27da3c260 AS runtime

ARG MISE_VERSION
ARG GH_VERSION
ARG GLAB_VERSION
# "latest" is resolved against the release channel at build time; pin a version to reproduce a build.
ARG CLAUDE_CODE_VERSION=latest

# curl is for agent chat: it uploads files with a PUT, and busybox wget cuts binary files at the
# first zero byte. tini reaps the orphans of a PTY session's tools. jq only reads the Claude
# manifest and is removed again.
#
# Every download is checked against the checksum of its own release. awk exits 1 when the asset
# has no line, so a missing line fails the build (an empty grep in a pipe would not). Nothing is
# installed under /data: it is mounted empty at runtime and only /data survives between turns.
USER root
RUN set -eu; \
    apk add --no-cache curl tini; \
    apk add --no-cache --virtual .build-deps jq; \
    tmp="$(mktemp -d)"; \
    cd "$tmp"; \
    fetch() { wget -q -O "$2" "$1/$2"; }; \
    verify() { \
      sum="$(awk -v f="$1" '{ n = $2; sub(/^\.\//, "", n) } n == f { print $1; found = 1 } END { exit !found }' "$2")"; \
      echo "${sum}  $1" | sha256sum -c -; \
    }; \
    mise_url="https://github.com/jdx/mise/releases/download/${MISE_VERSION}"; \
    mise_tar="mise-${MISE_VERSION}-linux-x64-musl.tar.gz"; \
    fetch "$mise_url" "$mise_tar"; \
    fetch "$mise_url" SHASUMS256.txt; \
    verify "$mise_tar" SHASUMS256.txt; \
    tar -xzf "$mise_tar" mise/bin/mise; \
    install -m 0755 mise/bin/mise /usr/local/bin/mise; \
    gh_url="https://github.com/cli/cli/releases/download/v${GH_VERSION}"; \
    gh_tar="gh_${GH_VERSION}_linux_amd64.tar.gz"; \
    fetch "$gh_url" "$gh_tar"; \
    fetch "$gh_url" "gh_${GH_VERSION}_checksums.txt"; \
    verify "$gh_tar" "gh_${GH_VERSION}_checksums.txt"; \
    tar -xzf "$gh_tar" "gh_${GH_VERSION}_linux_amd64/bin/gh"; \
    install -m 0755 "gh_${GH_VERSION}_linux_amd64/bin/gh" /usr/local/bin/gh; \
    glab_url="https://gitlab.com/gitlab-org/cli/-/releases/v${GLAB_VERSION}/downloads"; \
    glab_tar="glab_${GLAB_VERSION}_linux_amd64.tar.gz"; \
    fetch "$glab_url" "$glab_tar"; \
    fetch "$glab_url" checksums.txt; \
    verify "$glab_tar" checksums.txt; \
    tar -xzf "$glab_tar" bin/glab; \
    install -m 0755 bin/glab /usr/local/bin/glab; \
    claude_url="https://downloads.claude.ai/claude-code-releases"; \
    claude_platform="linux-x64-musl"; \
    claude_version="$CLAUDE_CODE_VERSION"; \
    if [ "$claude_version" = latest ]; then claude_version="$(curl -fsSL "$claude_url/latest")"; fi; \
    printf '%s' "$claude_version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.]+)?$' \
      || { echo "bad Claude Code version: $claude_version" >&2; exit 1; }; \
    curl -fsSL -o manifest.json "$claude_url/$claude_version/manifest.json"; \
    claude_sum="$(jq -r --arg p "$claude_platform" '.platforms[$p].checksum // empty' manifest.json)"; \
    [ -n "$claude_sum" ] || { echo "no $claude_platform checksum in the Claude $claude_version manifest" >&2; exit 1; }; \
    curl -fsSL -o claude "$claude_url/$claude_version/$claude_platform/claude"; \
    echo "${claude_sum}  claude" | sha256sum -c -; \
    install -m 0755 claude /usr/local/bin/claude; \
    cd /; \
    rm -rf "$tmp"; \
    apk del .build-deps; \
    install -d -o 65532 -g 65532 /var/cache/mise; \
    install -d -m 0755 /etc/claude-code

COPY --from=builder /out/kagent-claude /usr/local/bin/kagent-claude
COPY image/mise-config.toml /etc/mise/config.toml
COPY image/profile-mise.sh /etc/profile.d/mise.sh
COPY --chmod=0755 image/entrypoint.sh /usr/local/bin/kagent-claude-oauth
# /etc/claude-code is created above with 0755: COPY --chmod would give the new directory 0644 too.
COPY --chmod=0644 image/managed-settings.json /etc/claude-code/managed-settings.json

# The runtime may not set HOME, and gh, glab and git need it. PATH ends with the mise shims so a
# tool a repository installs cannot shadow claude, gh or glab. The mise cache is off /data
# (snapshotted every turn) and off /tmp (RAM).
ENV HOME=/data \
    MISE_DATA_DIR=/data/mise \
    MISE_CACHE_DIR=/var/cache/mise \
    PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/data/mise/shims \
    GH_PROMPT_DISABLED=1 \
    GH_NO_UPDATE_NOTIFIER=1 \
    GH_NO_EXTENSION_UPDATE_NOTIFIER=1 \
    GH_TELEMETRY=false \
    GLAB_NO_PROMPT=1 \
    GLAB_CHECK_UPDATE=false \
    GLAB_SEND_TELEMETRY=false

USER 65532:65532
WORKDIR /data
EXPOSE 80 8081

LABEL org.opencontainers.image.source="https://github.com/szymonrychu/kagent-claude-code"
LABEL org.opencontainers.image.description="Claude Code in a PTY as a drop-in image for kagent's built-in Claude harness"

ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/kagent-claude-oauth"]

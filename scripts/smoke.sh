#!/bin/bash
# Smoke test of the built image; no kagent controller is needed, so /readyz and the A2A port
# cannot be exercised here. Checks what is testable: runtime user, pinned claude CLI, the
# credential guard (exit non-zero with ANTHROPIC_API_KEY set), and that startup seeds a
# writable /data volume before failing at the missing kagent bootstrap.
set -eu
img=${1:?usage: smoke.sh IMAGE}
vol=smoke-data-$$
trap 'docker volume rm -f "$vol" >/dev/null' EXIT

[ "$(docker run --rm --entrypoint id "$img" -u)" = 1000 ] || { echo "not uid 1000" >&2; exit 1; }
docker run --rm --entrypoint claude "$img" --version | grep -E '^[0-9]+\.[0-9]+\.[0-9]+' \
  || { echo "claude --version failed" >&2; exit 1; }

if out=$(docker run --rm -e ANTHROPIC_API_KEY=sk-test "$img" 2>&1); then
  echo "guard did not stop the container" >&2; exit 1
fi
echo "$out" | grep -q 'ANTHROPIC_API_KEY is set' || { echo "unexpected guard output: $out" >&2; exit 1; }

# No key: the guard passes, the entrypoint seeds the config on the volume, then bootstrap fails.
if docker run --rm -v "$vol:/data" "$img" >/dev/null 2>&1; then
  echo "expected a bootstrap failure without a kagent controller" >&2; exit 1
fi
docker run --rm -v "$vol:/data" --entrypoint cat "$img" /data/claude/.claude.json | grep -q hasCompletedOnboarding \
  || { echo ".claude.json not seeded on /data" >&2; exit 1; }
echo "smoke ok"

#!/bin/bash
# Smoke test of the built image; no kagent controller is needed, so the A2A port and /readyz
# cannot be exercised here. Checks what is testable: runtime user, the latest native claude, the
# tools of the image, the managed settings, the OAuth entrypoint guard and that the binary stops
# with a clear error (not a crash) when the kagent bootstrap is missing.
set -eu
img=${1:?usage: smoke.sh IMAGE}
fail() { echo "smoke: $*" >&2; exit 1; }

[ "$(docker run --rm --entrypoint id "$img" -u)" = 65532 ] || fail "not uid 65532"

docker run --rm --entrypoint claude "$img" --version | grep -E '^[0-9]+\.[0-9]+\.[0-9]+' \
  || fail "claude --version failed"

for tool in tini mise gh glab curl; do
  docker run --rm --entrypoint sh "$img" -c "command -v $tool" >/dev/null || fail "$tool is missing"
done
docker run --rm --entrypoint tini "$img" --version >/dev/null || fail "tini does not run"
docker run --rm --entrypoint gh "$img" --version >/dev/null || fail "gh does not run"
docker run --rm --entrypoint glab "$img" --version >/dev/null || fail "glab does not run"
docker run --rm --entrypoint mise "$img" --version >/dev/null || fail "mise does not run"

entrypoint=$(docker inspect --format '{{json .Config.Entrypoint}}' "$img")
[ "$entrypoint" = '["/sbin/tini","--","/usr/local/bin/kagent-claude-oauth"]' ] || fail "unexpected entrypoint $entrypoint"

managed=$(docker run --rm --entrypoint sh "$img" -c 'stat -c "%u %a" /etc/claude-code/managed-settings.json && cat /etc/claude-code/managed-settings.json')
echo "$managed" | head -1 | grep -qx '0 644' || fail "managed-settings.json is not root-owned 0644"
echo "$managed" | grep -q RemoteTrigger || fail "managed-settings.json lacks the deny rules"
docker run --rm --user 65532:65532 --entrypoint sh "$img" -c 'test -x /etc/claude-code && cat /etc/claude-code/managed-settings.json' | grep -q RemoteTrigger \
  || fail "uid 65532 cannot read the managed settings"
docker run --rm --user 65532:65532 --entrypoint claude "$img" --version | grep -qE '^[0-9]+\.[0-9]+\.[0-9]+' \
  || fail "uid 65532 cannot run claude"

# The binary itself: -h prints the flags and exits 0.
docker run --rm --entrypoint kagent-claude "$img" -h 2>&1 | grep -q -- '-check' || fail "kagent-claude -h does not list -check"

# The entrypoint refuses to start without the OAuth token.
if out=$(docker run --rm "$img" 2>&1); then fail "the entrypoint started without CLAUDE_CODE_OAUTH_TOKEN"; fi
echo "$out" | grep -q 'CLAUDE_CODE_OAUTH_TOKEN is not set' || fail "unexpected entrypoint output: $out"

# With a token but no kagent bootstrap the binary exits non-zero with an error, not a panic, and
# the ANTHROPIC_API_KEY kagent always sets is dropped before it gets there.
if out=$(docker run --rm -e CLAUDE_CODE_OAUTH_TOKEN=placeholder -e ANTHROPIC_API_KEY=sk-test "$img" 2>&1); then
  fail "expected a bootstrap failure without a kagent controller"
fi
echo "$out" | grep -qE 'panic:|goroutine [0-9]+' && fail "the binary crashed: $out"
echo "$out" | grep -q 'claude harness stopped' || fail "no clear error from the binary: $out"
echo "smoke ok"

#!/bin/bash
# kagent always sets ANTHROPIC_API_KEY, and Claude Code prefers it over the
# OAuth token. Drop every credential that outranks CLAUDE_CODE_OAUTH_TOKEN.
set -euo pipefail

unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_PROFILE
unset CLAUDE_CODE_USE_BEDROCK CLAUDE_CODE_USE_VERTEX CLAUDE_CODE_USE_FOUNDRY

if [ -z "${CLAUDE_CODE_OAUTH_TOKEN:-}" ]; then
  echo "CLAUDE_CODE_OAUTH_TOKEN is not set" >&2
  exit 1
fi

exec /usr/local/bin/kagent-claude "$@"

#!/bin/bash
# Seed the claude config on the /data volume (a baked-in copy would be hidden by the mount), then
# exec the binary. hasCompletedOnboarding avoids the first-run picker with only an OAuth token.
set -eu
dir="${CLAUDE_CONFIG_DIR:-${HOME:-/data}/.claude}"
mkdir -p "$dir"
[ -e "$dir/.claude.json" ] || printf '{"hasCompletedOnboarding": true}\n' > "$dir/.claude.json"
exec /usr/local/bin/kagent-claude-code "$@"

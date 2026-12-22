# Changelog

## Unreleased

### Added

- PTY core for an interactive Claude Code harness (S-90): `internal/pty` (process, screen ring,
  fatal scanner), `internal/session` (boot, dialogs, turns, lanes, interrupt, relaunch),
  `internal/hooks` (loopback HTTP hook server with a pluggable PreToolUse decider),
  `internal/settings` (`--settings` and `.claude.json` rendering), `internal/transcript` (parser
  and tailer), `internal/redact`, and a fake claude for tests. Not wired into the binary yet.

## v0.1.0 - 2026-12-09

First release: Claude Code as a kagent 1.x BYO A2A agent (S-315).

### Added

- Go A2A executor running `claude -p` per message with `--resume`, contextId map on /data, credential guard.
- Image (non-root, claude CLI pinned), CI, build, release and example manifests.

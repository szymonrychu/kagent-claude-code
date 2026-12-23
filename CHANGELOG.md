# Changelog

## v0.3.0 - 2026-12-23

Mid-turn messages (S-90, T-724).

### Added

- `internal/inbox` and a per-turn poller in the Runner: with `ANY_AGENTS_INBOX_URL` set, messages
  sent to the session through any-agents are long-polled while a turn runs, typed into the live
  turn with `Session.DeliverInto` (regular or interrupt lane; only into the running turn, never a
  new turn) and acked `delivered` or `refused` (`approval_pending` only for a claim in flight as an approval starts, `dialog_open`, `turn_ended`,
  ...). A message Claude runs as a follow-on turn is streamed in the same A2A turn (at most 8
  follow-on turns, 10s wait for each to start). While an approval is pending the poller does not poll: messages stay in the any-agents inbox and the resumed turn claims them first (decision 314). No credential is sent; the egress gateway injects
  the actorJwt.

## v0.2.0 - 2026-12-22

PTY harness for kagent's built-in Claude seam (S-90). Breaking: this replaces the BYO 0.1.0 agent.
The Harness must now use `claude: {}` plus `workload.image`, no longer `byo: {}`.

### Added

- `cmd/kagent-claude` and `internal/harness`: a drop-in image for kagent v1.0.2's built-in Claude
  harness (same bootstrap bundle, A2A executor and continuation store) that drives interactive
  Claude Code in a PTY instead of `claude -p`. One live session per Actor; later turns reuse it,
  a restarted Actor resumes it with `--resume`.
- Approvals: tools of MCP servers with `require_approval` and `AskUserQuestion` park the turn as
  an A2A input-required task through a PreToolUse http hook. Resume answers the waiting hook; after
  an Actor suspension the pending record on `/data` is replayed as a prompt. Parallel protected
  calls are denied while one is pending.
- `Runner.Deliver`, a seam for typing text into a running turn (refused while an approval is pending); the inbox poller uses `Session.DeliverInto`, not this.
- Image on `ghcr.io/kagent-dev/kagent/claude-harness:1.0.2`: latest Claude Code native musl build
  (sha256 checked against its manifest), tini, mise, gh, glab, the OAuth entrypoint and a static
  `/etc/claude-code/managed-settings.json` (tested against `settings.RenderManaged`).
- `NOTICE` for the code derived from kagent-dev/kagent v1.0.2 (Apache-2.0).

### Removed

- The BYO executor (`cmd/kagent-claude-code`, `internal/claude`), `entrypoint.sh` and the
  `STATE_DIR`, `WORKSPACE`, `CLAUDE_BIN`, `PERMISSION_MODE` settings.

### Changed

- Behaviour difference from kagent's stock image: this image keeps the managed deny list of the
  current production oauth image (`RemoteTrigger`, `WebFetch`, `WebSearch`) in
  `/etc/claude-code/managed-settings.json`.
- The image runs as uid 65532 on alpine; a strict Claude version in the bootstrap config no longer
  fails the start (the version is only logged).

## v0.1.0 - 2026-12-09

First release: Claude Code as a kagent 1.x BYO A2A agent (S-315).

### Added

- Go A2A executor running `claude -p` per message with `--resume`, contextId map on /data, credential guard.
- Image (non-root, claude CLI pinned), CI, build, release and example manifests.

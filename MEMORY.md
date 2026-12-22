# Memory

- 2026-12-09 Go, not Python (user D4); kagent 1.x BYO (D1), built on kagent `go/adk/pkg/app`.
- 2026-12-09 Credential via EgressPolicy Bearer injection from Secret `agents-orchestrator-claude`
  (D3); the process only sees placeholder `kagent-credential-injected`, no ModelConfig, so no API key.
- 2026-12-09 Round-trip test uses the a2a-go handler on bufconn, not a cluster.
- 2026-12-09 Image: debian slim (glibc) with the native claude from the official installer, version
  pinned like claude-code-wrapper. `.claude.json` is seeded by `entrypoint.sh` at start because
  `/data` is a volume that hides baked files.
- 2026-12-09 Release is CHANGELOG-driven: `release.yml` tags after a green main build and retags the
  sha image as `X.Y.Z`; version source is CHANGELOG only (no VERSION file).
- 2026-12-09 Harbor push uses 10MB blob chunks (and blob-max): through Cloudflare the upload runs
  ~300KB/s, so 50MB chunks exceeded the 100s origin timeout (HTTP 524, client disconnects).
- 2026-12-22 PTY core (S-90, decision 317): interactive claude in a PTY, never `claude -p` (print
  mode assembles a different harness); the TUI is only read for boot dialogs, ready markers, fatal
  patterns and open dialogs, turn results come from the Stop hook and the transcript.
- 2026-12-22 Hooks are Claude `http` hooks served by a loopback `internal/hooks` server (bearer
  token written into the 0600 `--settings` file), not a relay binary like ccw-hook: no extra binary
  in the image and PreToolUse can block on the HTTP request (timeout 86400s). The decision is a
  pluggable `Decider`; an error or panic answers deny (fail closed).
- 2026-12-22 Prompts carry markers `<!-- kagent turn: ID -->` and `<!-- kagent message: ID -->`
  (ccw used `ccw turn`); a Stop whose session id or last seen turn marker names something else is
  ignored, which is how a stale Stop of the previous turn is told apart.
- 2026-12-22 Only two message lanes (regular = Enter, queued by Claude to the next tool boundary;
  interrupt = Ctrl+Enter CSI-u `ESC[13;5u`, send now). A message still unread when its turn ends is kept
  (never retyped): Claude runs it as a turn of its own (message_delivered with NewTurn, then
  turn_started); one still unread when a later turn ends is dropped (`not_delivered`).
- 2026-12-22 `go test -race` needs cgo and gcc, which the dev sandbox lacks (mise sets
  CGO_ENABLED=0); the PTY tests were not run with the race detector locally. `go mod tidy` could
  not finish offline, so go.mod was edited by hand (creack/pty, x/sys direct); run tidy in CI.
- 2026-12-22 The hooks Decider (PreToolUse allow/deny/ask, long timeout) is the seam PR 2's approvals plug into.
- 2026-12-22 The PTY process group is killed while the leader is still a zombie (`waitid` with
  `WNOWAIT`, then SIGKILL `-pid`, then reap): only then can the group id not be reused, and a
  tool's children must not outlive a crashed claude. Do not simplify back to a plain `cmd.Wait`.
- 2026-12-22 Text Claude still has queued when a turn is interrupted runs as the next turn, like
  after a normal end (ccw fake `send_queued`); the fake's `drop_queue` option covers the drop path.

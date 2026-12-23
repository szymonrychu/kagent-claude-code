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
  turn_started; only a message the poller typed, not one from `Runner.Deliver`; the typed set is
  kept across an approval park and the typing is counted in flight so a Stop cannot race the
  record);
  one still unread when a later turn ends is dropped (`not_delivered`).
- 2026-12-22 `go test -race` needs cgo and gcc, which the dev sandbox lacks (mise sets
  CGO_ENABLED=0); the PTY tests were not run with the race detector locally. `go mod tidy` could
  not finish offline, so go.mod was edited by hand (creack/pty, x/sys direct); run tidy in CI.
- 2026-12-22 The hooks Decider (PreToolUse allow/deny/ask, long timeout) is the seam PR 2's approvals plug into.
- 2026-12-22 The PTY process group is killed while the leader is still a zombie (`waitid` with
  `WNOWAIT`, then SIGKILL `-pid`, then reap): only then can the group id not be reused, and a
  tool's children must not outlive a crashed claude. Do not simplify back to a plain `cmd.Wait`.
- 2026-12-22 Text Claude still has queued when a turn is interrupted runs as the next turn, like
  after a normal end (ccw fake `send_queued`); the fake's `drop_queue` option covers the drop path.
- 2026-12-22 Built-in seam (S-90, T-723): the image is kagent's `claude-harness:1.0.2` with our
  `kagent-claude` binary at the same path, so the Harness uses `claude: {}` + `workload.image`.
  `internal/harness` forks kagent's executor/adapter (Apache-2.0, NOTICE) and swaps the `claude -p`
  driver for the PTY Runner; go.mod pins kagent go to the v1.0.2 commit f718be28e078.
- 2026-12-22 No `kagent_hitl` permission MCP server and no `--permission-prompt-tool`: approvals are
  the PreToolUse hook. A protected call (require_approval MCP server or AskUserQuestion) makes
  `Run` return `Outcome.Pending` while the hook HTTP request and the PTY keep waiting. The hold
  lasts until HookTimeout - ApprovalMargin, then the hook is denied (Claude Code runs the tool on
  a hook timeout) and the owner's later answer is replayed as a prompt (decision 337). A server
  is protected by prefix match on `mcp__<server>__` (like kagent ApprovalBroker.protects). One
  approval at a time; extra protected calls are denied. An approved replay (restored record or
  hold ran out) reports no execution span for the original call: the replayed call gets a new
  tool_use id and its own ToolCall/ToolResult (decision 337).
- 2026-12-22 Restore after Actor suspension: `/data/adapter/pty-pending.json` (0600) keeps the
  request. The PTY and hook are gone, so Resume boots `--resume <sessionId>` and types a replay
  prompt; an approval also allows exactly one equal call without asking again. Once an allow is
  handed over the record gets `resuming`; a restart then drops it and returns ErrSessionAbandoned
  (the call may already have run), like kagent's phases.
- 2026-12-22 Strict version off (decision 313): `claude --version` is logged, a mismatch with the
  compiler's pinned version never fails start. The telemetry gate is gone (decision 316).
- 2026-12-22 `--setting-sources ""` is kept as in kagent: user/project settings stay off, the
  `--settings` file, managed settings, `--plugin-dir` skills and MCP config still apply. Not
  verified against a live interactive Claude here (no credentials); if it breaks boot, drop it from
  `adapter.go`.
- 2026-12-22 Unverified against real Claude Code: an allow with `updatedInput` answering
  AskUserQuestion (kagent used the same hook output in print mode), and an http hook held open for
  hours. Both are only exercised against the fake claude.
- 2026-12-22 Session events carry no sidechain info, so `ParentToolID` stays empty and subagent
  tool calls are not reported (the session core drops them).
- 2026-12-22 Each new Session registers its hook handlers on the one hook server (no removal API);
  a replaced session leaves inert handlers behind, which only matters after a claude death.
- 2026-12-22 `image/managed-settings.json` is generated by `go test ./internal/settings -run
  ImageManaged -update-managed` and checked against `settings.RenderManaged` by the same test.
- 2026-12-23 Mid-turn messages (S-90, T-724, decisions 309, 312, 314, 336): with
  `ANY_AGENTS_INBOX_URL` set, `Runner` runs one poller per active turn (started in `drive` and in
  the live resume, stopped when either returns, so none runs while parked) for the turn's
  contextId, started only after the prompt was submitted. "Delivered" means typed into the input
  queue of the running turn (`Session.DeliverInto`, never a new turn); a message with no running
  turn is refused `turn_ended` (`not_ready` before the turn started). An ack that fails after its
  retries stays owed on the Runner and is retried with backoff before any later poll, also by the
  next turn's poller. At stop a poll in flight finishes in the background (uncancelled, bounded);
  what it claims is refused `approval_pending` if the turn was parked for an approval at stop
  (decided at stop, not when the poll returns), `turn_ended` otherwise, and the next poller waits
  for it. Backoff 1s doubling to 30s (404/403 start at 30s).
- 2026-12-23 Decision 314 (approval pending): the poller keeps polling while `hasPending()` (hook
  blocked); a message claimed then is acked refused `approval_pending` and any-agents answers the
  sender with a notice, it is not queued. The poller does not run while the turn is parked
  (`resumeLive` restarts it); messages typed before the hook blocked stay in `r.typed` across the
  park. Never type into the PTY then: the Actor may be suspended and the PTY die. Acks flush under a
  channel semaphore (`inboxState.flush`) that `settleInbox` waits on with its ctx, so a slow
  background ack never holds a turn end. `followOn` holds a NewTurn event whose message is still
  being typed (`r.typing`>0, `claimRead`) until `deliverInto` records it.
- 2026-12-23 The egress gateway replaces only a header the request sends (kagent v1.0.2
  EgressPolicy authentication), so the inbox client always sends the placeholder `Authorization:
  Bearer kagent-credential-injected`. Not verified against a live gateway.
- 2026-12-23 One A2A turn per message: when Claude runs a message the poller typed as a turn of its
  own (typed after the last tool step; `message_delivered` with NewTurn), `consume` stays in the
  same Run/Resume and streams that follow-on turn too, with the poller running. It returns the last
  turn's outcome once no typed message is unread; at most 8 follow-on turns, and 10s wait for one
  to start. A failed or interrupted turn ends the Run at once.

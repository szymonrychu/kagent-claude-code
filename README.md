# kagent-claude-code

A drop-in image for kagent v1.0.2's built-in Claude harness. The kagent controller compiles the
Harness (`claude: {}`) into its usual bootstrap bundle and starts `workload.image`; this image
keeps kagent's A2A executor, continuation store and `/data` layout, but replaces the `claude -p`
driver with interactive Claude Code in a PTY, on a Claude subscription token (OAuth).

Why the PTY: print mode assembles a different harness than the interactive one. Here turn results
come from Claude's hooks and transcript, the screen is only read for boot dialogs, the ready
marker, fatal errors and open dialogs.

## Policy guard

Single owner only. The agent runs the owner's own subscription token for the owner's own use.
Never expose it to other users or tenants and never route other people's requests through it
(Anthropic's terms forbid intermediating plan credentials). Keep the kagent UI internal.

## Use

Pin the image by digest (the CRD requires `@sha256`; resolve with `regctl image digest`). Do not
set `byo`: the built-in Claude seam is selected with `claude: {}`.

```yaml
apiVersion: api.kagent.dev/v1alpha3
kind: EgressPolicy
metadata: {name: claude-oauth, namespace: agents}
spec:
  destinations:
    - origin: https://api.anthropic.com
      authentication:
        header: Authorization
        prefix: "Bearer "
        secretKeyRef: {name: agents-orchestrator-claude, key: CLAUDE_CODE_OAUTH_TOKEN}
---
apiVersion: api.kagent.dev/v1alpha3
kind: Harness
metadata: {name: claude-code, namespace: agents}
spec:
  claude: {}
  workload:
    image: harbor.szymonrichert.pl/containers/kagent-claude-code:0.2.0@sha256:<digest>
  env:
    # Placeholder only: the egress gateway replaces the Authorization header with the real token.
    - {name: CLAUDE_CODE_OAUTH_TOKEN, value: kagent-credential-injected}
  substrate:
    workerPoolRef: {name: <worker-pool>}
    snapshotPolicy: {location: <snapshot-location>}
---
apiVersion: api.kagent.dev/v1alpha3
kind: Agent
metadata: {name: claude-code, namespace: agents}
spec:
  harnessRef: {name: claude-code}
  egressPolicyRefs: [{name: claude-oauth}]
```

Field names follow the kagent v1.0.2 `v1alpha3` types; check them against your cluster. The Secret
lives in the EgressPolicy namespace and the Substrate credential provider must be granted it.

Entrypoint: `tini -- kagent-claude-oauth`. kagent always sets `ANTHROPIC_API_KEY` (Claude prefers it
over OAuth), so the entrypoint unsets `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`,
`ANTHROPIC_PROFILE` and the Bedrock/Vertex/Foundry switches, requires `CLAUDE_CODE_OAUTH_TOKEN`
and execs `kagent-claude`. tini reaps what a session's tools leave behind.

## Behaviour

- One live Claude session per Actor. The first turn starts `claude --session-id <uuid>` and binds
  the id in kagent's continuation store; later turns reuse the process. After a restart the id is
  resumed with `--resume`.
- Claude Code is the latest native musl build resolved at image build time (the manifest checksum
  is verified). A strict version in the kagent config never fails the start; `claude --version`
  is logged.
- Skills, the system prompt, agents and MCP servers come from the kagent config and are
  materialized like kagent's built-in harness does (`--plugin-dir`, `--append-system-prompt-file`,
  `--agents`, `--mcp-config --strict-mcp-config`). There is no `kagent_hitl` MCP server.
- `/etc/claude-code/managed-settings.json` (root-owned) denies `RemoteTrigger`, `WebFetch` and
  `WebSearch` and the agent view.

### Approvals

MCP servers with `require_approval`, and Claude's `AskUserQuestion`, park the turn as an A2A
input-required task. The PreToolUse http hook request and the PTY keep waiting until the owner
answers: approve lets the call run, deny returns the rejection reason to Claude, answers to a
question travel back as `updatedInput`. Only one approval is open at a time; a second protected
call is denied with "Only one approval at a time; retry this call after the pending one."
Cancel denies the call, interrupts the turn and clears the record.

After an Actor suspension the PTY and hook are gone. The pending request is kept in
`/data/adapter/pty-pending.json`; kagent restores the task as input-required, and the answer boots
`claude --resume`, then types a replay prompt: for an approval "The owner approved your pending
call to X with input {...}. Call it again now with the same input." (that one call is allowed
without asking again), for a denial "The owner denied your call to X: reason. Do not retry it.",
for answers "The owner answered your questions: ...". If an answer was already handed to Claude
before the restart the record is kept and every `RestorePending` call returns
`runtime.ErrSessionAbandoned` (the task fails with "cannot be resumed"), because the call may have
run. This mirrors kagent's Claude driver (abandoned phase): kagent's executor restores before every
admission, so the abandoned Actor accepts no further turn, and a new session means a replaced
Actor with a fresh state directory.

### Lanes

Messages sent into a running turn are typed by the inbox poller below through
`Session.DeliverInto` (via `deliverInto`); `Runner.Deliver` is not the transport. The regular lane
is Enter (Claude takes it at the next tool boundary), the interrupt lane is Ctrl+Enter (now).
Nothing is typed while an approval is pending.

### Mid-turn messages

With `ANY_AGENTS_INBOX_URL` set (for example
`http://any-agents-server.any-agents.svc.cluster.local:8085`) the harness long-polls the
any-agents inbox of the session while a turn runs. The session id is the A2A contextId of the
turn. Each claimed message is typed into the running turn only (`Session.DeliverInto`, never a new
turn; lane `interrupt` is Ctrl+Enter, anything else Enter) and then acked `delivered`, meaning it
is in Claude's input queue of the running turn and reaches the model at the next tool boundary. A
message is never started as a new turn by the poller. One that cannot be typed is acked `refused`
with a short reason (`approval_pending`, `dialog_open`, `no_session`, `session_dead`,
`turn_ended`, `not_ready`, ...), and any-agents queues it for later, except `approval_pending`:
any-agents answers the sender with a notice and does not queue it (decision 314). No poll is sent
while an ack is outstanding: a failed ack is retried with backoff, also by the next turn. Polling
starts once the prompt is submitted and stops when the turn ends or parks for an approval. While
an approval is pending (the hook is blocked, before the park) a claimed message is refused
`approval_pending`; nothing is typed into the waiting PTY, which may be gone if the Actor is
suspended. A poll in flight finishes in the background and what it claims is refused
`approval_pending` if the turn parked for an approval, `turn_ended` otherwise. If Claude runs a
message the poller typed as a follow-on turn after the first one ends, that turn is streamed in
the same A2A turn (the result is the last turn's; at most 8 follow-on turns, 10s wait for each to
start). Messages typed before an approval parks the turn are still followed after the resume. At
turn end an ack never holds the turn up: it is retried in the background and before the next poll,
and the next poller waits for it only until its own turn ends. Failed polls back off from 1s to
30s. Message text is never logged. Unset the variable and nothing is polled.

The harness always sends the placeholder `Authorization: Bearer kagent-credential-injected` on
poll and ack, and the Substrate egress gateway replaces it with the session's actorJwt. The
gateway only replaces a header the request sends. Policy (kagent v1.0.2):

```yaml
apiVersion: api.kagent.dev/v1alpha3
kind: EgressPolicy
metadata:
  name: any-agents-inbox
  namespace: agents
spec:
  destinations:
  - origin: http://any-agents-server.any-agents.svc.cluster.local:8085
    authentication:
      header: Authorization
      prefix: "Bearer "
      actorJwt:
        audiences: [any-agents]
        expirationSeconds: 900
```

kagent applies an EgressPolicy only to Agents in its namespace that list it, so the Agent must
reference `any-agents-inbox` in `egressPolicyRefs`, and the Harness must set the URL (the rest of
the Agent and Harness is as in the example under Use):

```yaml
# Harness spec.env, next to CLAUDE_CODE_OAUTH_TOKEN
- {name: ANY_AGENTS_INBOX_URL, value: "http://any-agents-server.any-agents.svc.cluster.local:8085"}
---
# Agent spec
egressPolicyRefs: [{name: claude-oauth}, {name: any-agents-inbox}]
```

any-agents answers 404 when the caller is not the session's agent actor and 403 when it is not
an agent; the poller then retries only every 30s.

## Layout

| Path | Role |
|------|------|
| `cmd/kagent-claude` | fork of kagent's harness main (bootstrap, agent card, telemetry, A2A app) |
| `internal/harness` | executor, adapter (materialized files, env) and the PTY `Runner` with approvals |
| `internal/inbox` | any-agents session inbox client (poll, ack) |
| `internal/pty`, `session`, `hooks`, `settings`, `transcript`, `redact` | PTY core (S-90 PR 4) |
| `internal/testing/fakeclaude` | scripted fake claude TUI for the tests |
| `image/` | OAuth entrypoint, managed settings (static, checked against `settings.RenderManaged`), mise config |

## Develop, release, roll back

    mise run lint
    mise run test
    mise run build

Tests run against the fake claude and need a Linux PTY; `mise run test:race` needs cgo and gcc.
`build.yml` lints and tests on PRs and main; the image job builds the image, smoke tests it
(`scripts/smoke.sh`) and, on main, pushes `harbor.szymonrichert.pl/containers/kagent-claude-code:<short sha>`.
To release, add a `## vX.Y.Z - date` section at the top of `CHANGELOG.md` in a PR and merge it:
`release.yml` tags the commit and retags the built image as `X.Y.Z` and `latest`. Never push a tag
by hand; deploy only the `X.Y.Z@sha256` form.

Rollback: set `workload.image` of the Harness back to the previous `X.Y.Z@sha256`. To return to
kagent's own harness image use `ghcr.io/kagent-dev/kagent/claude-harness:1.0.2@sha256:d1a289d3...`
(that image runs `claude -p` and the `kagent_hitl` approval server). Releases before 0.2.0 were a
BYO agent (`byo: {}`) and do not work with `claude: {}`.

Derived code from kagent-dev/kagent v1.0.2 is Apache-2.0, see `NOTICE`.

# kagent-claude-code

Claude Code as a kagent 1.x bring-your-own (BYO) A2A agent. One Go binary built on kagent's
`go/adk/pkg/app` serves gRPC A2A on `:80` (readiness on `:8081`) and runs `claude -p` per A2A
message on a Claude subscription token, resuming sessions by contextId.

## Policy guard

Single owner only. The agent runs the owner's own subscription token for the owner's own use.
Never expose it to other users or tenants and never route other people's requests through it
(Anthropic's terms forbid intermediating plan credentials). Keep the kagent UI internal.

## Credential path

The binary starts `claude` with `CLAUDE_CODE_OAUTH_TOKEN=kagent-credential-injected`. An
EgressPolicy makes the kagent egress gateway replace the `Authorization` header with
`Bearer <real token>` from a Secret, so the real token never enters the pod env or snapshots. Bind
no ModelConfig (it would inject `ANTHROPIC_API_KEY`). The binary exits non-zero at start if
`ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN` or `apiKeyHelper` is set.

## Configuration

| Env | Default | Meaning |
|-----|---------|---------|
| `STATE_DIR` | `/data` | holds `sessions.json` (contextId to claude session id) |
| `WORKSPACE` | `/data/workspace` | claude working directory |
| `CLAUDE_BIN` | `claude` | claude CLI path |
| `PERMISSION_MODE` | `bypassPermissions` | claude permission mode |
| `PORT` | agent config, else `80` | gRPC A2A port |
| `HOME`, `CLAUDE_CONFIG_DIR` | `/data`, `/data/claude` | image defaults; only `/data` survives Actor resume |

The image runs as uid 1000, sets `DISABLE_AUTOUPDATER=1`, and its entrypoint seeds
`$CLAUDE_CONFIG_DIR/.claude.json` with `{"hasCompletedOnboarding": true}` when missing (on the
volume, since a baked copy would be hidden by the `/data` mount).

## Example manifests (not applied by this repo)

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
  byo: {}
  workload:
    # Harbor semver tag plus digest; the CRD requires @sha256 (resolve with `regctl image digest`).
    image: harbor.szymonrichert.pl/containers/kagent-claude-code:0.1.0@sha256:<digest>
    command: ["/usr/local/bin/entrypoint.sh"]
  env:
    - {name: DISABLE_AUTOUPDATER, value: "1"}
    - {name: CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC, value: "1"}
  substrate:
    workerPoolRef: {name: <worker-pool>}   # WorkerPool in the same namespace
    snapshotPolicy: {location: <snapshot-location>}   # no whitespace
---
apiVersion: api.kagent.dev/v1alpha3
kind: AgentTemplate
metadata: {name: claude-code, namespace: agents}
spec: {}   # no modelConfig on purpose
---
apiVersion: api.kagent.dev/v1alpha3
kind: Agent
metadata: {name: claude-code, namespace: agents}
spec:
  template:
    ref: {name: claude-code}
  harnessRef: {name: claude-code}
  egressPolicyRefs: [{name: claude-oauth}]
```

Fields follow the kagent v1.0.1 `v1alpha3` types. The Secret must live in the EgressPolicy namespace and the Substrate credential provider must be
granted that namespace.

kagent 1.x needs gRPC on port 80 while the container runs as uid 1000. Binding :80 as uid 1000
needs one of: (a) the `cap_net_bind_service` file capability on the binary, which only works if the
pod allows privilege escalation (no `allowPrivilegeEscalation: false`, so no `no_new_privs`) and
keeps `NET_BIND_SERVICE` in its bounding set (not `drop: [ALL]`); or (b) the pod sysctl
`net.ipv4.ip_unprivileged_port_start=0`. Whether kagent Substrate Actors allow either is to be
verified in the cluster follow-up spec.

## Develop and release

    mise run lint
    mise run test
    mise run build

`build.yml` lints and tests on PRs and main; the image job runs only after both pass, builds the
image, smoke tests it (`scripts/smoke.sh`) and, on main, pushes `harbor.szymonrichert.pl/containers/kagent-claude-code:<short sha>`.
To release, add a `## vX.Y.Z - date` section at the top of `CHANGELOG.md` in a PR and merge it:
`release.yml` then tags the commit and retags the built image as `X.Y.Z` and `latest`. Never push
a tag by hand; deploy only the `X.Y.Z@sha256` form.

## PTY core packages (S-90, in progress)

`internal/` also holds the building blocks of a harness that drives interactive Claude Code in a
PTY (never `claude -p`), ported from claude-code-wrapper. They are not wired into the binary yet.

| Package | Role |
|---------|------|
| `internal/pty` | `Process` (creack/pty, own session and controlling tty, 50x200, bracketed-paste `SendPrompt`, spaced ESC, TERM/KILL close), `Ring` (64 KiB screen tail read as whitespace-free text), `Scanner` (fatal patterns across chunks) |
| `internal/session` | `Session` state machine (boot dialogs, ready, turns, regular and interrupt lanes, interrupt, fatal scan, crash relaunch with `--resume`) emitting `Event`s to a `Listener` |
| `internal/hooks` | loopback HTTP server for Claude's `http` hooks, bearer auth, pluggable fail-closed PreToolUse `Decider` |
| `internal/settings` | renders the `--settings` JSON and seeds `<CLAUDE_CONFIG_DIR>/.claude.json` |
| `internal/transcript` | JSONL transcript parser and tailer (assistant text, tool calls, usage, `kagent turn/message` markers, interrupt lines) |
| `internal/redact` | secret masking for final text, screen tails, transcript text and tool payloads |
| `internal/testing/fakeclaude` | scripted fake claude TUI used by the tests (built by `internal/testing/fakebin`) |

Tests run against the fake claude and need a Linux PTY; `mise run test` takes about a minute and
`mise run test:race` runs them with the race detector (needs cgo and gcc).

# kagent-claude-code

Go drop-in image for kagent v1.0.2's built-in Claude harness (`claude: {}` + `workload.image`): it
drives interactive Claude Code in a PTY and runs on a subscription token. Read `README.md`,
`MEMORY.md`, `ROADMAP.md` first.

- `mise run lint`, `mise run test`, `mise run build`; use these, not raw go commands.
- Single owner only, never expose the agent (see README policy guard).
- Never set `ANTHROPIC_API_KEY`; the credential is gateway-injected and the entrypoint drops it.
- Never `claude -p`: the PTY core (`internal/pty`, `session`, `hooks`) is the only way in.
- `internal/harness` is forked from kagent v1.0.2 (Apache-2.0, see `NOTICE`); keep the
  "Derived from" headers and update `NOTICE` when forking more.
- `image/managed-settings.json` is generated: `go test ./internal/settings -run ImageManaged
  -update-managed`.
- Release: CHANGELOG `## vX.Y.Z` section on main; workflows tag and retag. No hand tags, deploy
  only `X.Y.Z@sha256` images.
- ASCII only, no em dashes; update `MEMORY.md` on non-obvious decisions.

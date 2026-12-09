# kagent-claude-code

Go kagent 1.x BYO A2A agent that runs Claude Code on a subscription token. Read `README.md`,
`MEMORY.md`, `ROADMAP.md` first.

- `mise run lint`, `mise run test`, `mise run build`; use these, not raw go commands.
- Single owner only, never expose the agent (see README policy guard).
- Never set `ANTHROPIC_API_KEY`; the credential is gateway-injected.
- Release: CHANGELOG `## vX.Y.Z` section on main; workflows tag and retag. No hand tags, deploy
  only `X.Y.Z@sha256` images.
- ASCII only, no em dashes; update `MEMORY.md` on non-obvious decisions.

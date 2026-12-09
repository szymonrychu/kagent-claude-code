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

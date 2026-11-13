# iximiuz Labs adapter

Project mode: **Production**. This executable implements the generic controller's
shared `pkg/provider` subprocess protocol. Keep all provider-specific behavior here.
Do not duplicate SDK types or import controller internal packages.

Read before changes:

- `README.md`: setup, explicit lifecycles, account binding, compute/runtime options.
- `docs/runtime.md`: MCP invariants, private bootstrap, readiness, drain, recovery.
- `docs/deployment.md`: static binary, image, Compose, and hosting recipes.
- `CHANGELOG.md`: release history and behavior changes.
- `controller.example.json`, `.env.example`: private controller binding example.

Canonical modules are `github.com/javulticat/grc-adapter-ixlabs` and
`github.com/javulticat/gitlab-runner-controller`. The published SDK is pinned in
`go.mod` and verified by `go.sum`. Builds, checks, CI, and Docker must work with
only this repository checked out and `GOWORK=off`. Keep workspaces and local
replacements out of the distributed source.

Run `make check` and `make vuln`; image changes also require `make smoke`, which
builds the combined image from the root Dockerfile. It uses the digest-pinned
published controller image and requires no build arguments, credentials, or Git
metadata. Binaries execute from the image, never the writable state volume.
Use local fixtures only. Do not call authenticated APIs or mutate cloud resources
as a test. Never print raw provider responses, runner configuration, or commands
containing secrets. Do not infer lifecycle or replace missing resources.
Source archives under `reference/`, credentials, and harness settings stay ignored.
Retained shell managers keep the configured user's home in an owned named volume
on the playground's Docker host. Preserve that volume across manager recreation.
Describe controller hosting generically. Keep examples unchanged unless asked.

# Changelog

## v0.1.3 — 2026-12-13

- Build against the published GitLab Runner Controller v0.2.0 SDK and bundle the
  digest-pinned v0.2.0 controller image.
- Pin Go 1.27.5 for builds and CI vulnerability checks.
- Document per-pool runner settings and cover adapter defaults for `null` runner
  options with a regression test.

## v0.1.2 — 2026-11-15

- Resolve retained runner image tags with registry manifest `HEAD` checks before
  startup. Compare local repository digests and pull changed images by digest
  through the existing bounded worker before launching. Keep the local tag
  current without interrupting running managers or changing digest-pinned images.
- Skip image downloads and Docker Hub pull quota consumption for unchanged tags.
  Preserve cached startup when registry checks or refresh pulls fail, with fixed
  diagnostics through the existing provider protocol.
- Keep registry digest checks anonymous, including public registry token
  exchanges, without reading Docker credentials or running credential helpers.
- Remove recorded replaced images after manager startup when no container or
  remaining tag uses them. Retain deferred image IDs for later starts, protect
  cached fallback images, and report cleanup failures through fixed diagnostics.
- Document registry access, cached startup, and next-start refresh behavior, and
  update adapter version declarations to v0.1.2. Keep the independently pinned
  controller SDK and controller base image at v0.1.1.

## v0.1.1 — 2026-11-13

- Resolve retained shell users and canonical homes through Docker's selected-image
  user resolution. Remove account-database paths from remote commands and clear
  inherited `HOME` overrides before probing the image. Preserve existing home
  volumes, identity checks, and fail-closed manager replacement.
- Audit outbound MCP commands, uploaded files, startup files, and initialization
  tasks for firewall-blocked account paths across both lifecycles and executors.
- Populate provider error diagnostics with the failing MCP tool, observed HTTP
  status, numeric JSON-RPC code, or a fixed recognized Cloudflare block/challenge
  code. Keep response bodies, remote messages, proxy identifiers, and secrets out
  of diagnostics without changing retry or side-effect guarantees.
- Include fixed diagnostic reasons for adapter validation and result failures,
  with command stages and exit codes for startup, health, drain, image handling,
  and configuration preparation. Preserve pending results and creation uncertainty.
- Pin the published controller SDK and multi-platform controller base image to
  v0.1.1, including the image digest, and update adapter version declarations.

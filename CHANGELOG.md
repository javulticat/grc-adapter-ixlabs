# Changelog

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

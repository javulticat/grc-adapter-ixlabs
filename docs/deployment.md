# Controller deployment

The adapter must be executable inside the controller's filesystem and compatible
with its OS and architecture. A scratch controller image has no shell, dynamic
loader, or Go compiler. Compile with `CGO_ENABLED=0` for static execution and point
the controller's command environment variable to a JSON array containing the
absolute adapter path. No token belongs in that array.

## Combined container image

Build from this repository's root:

```sh
docker build -t gitlab-runner-controller-ixlabs:local .
```

`make container` runs the same build. The root Dockerfile compiles the static
adapter against the published SDK, then adds it to the published controller image
pinned by digest. No other checkout, local base image, Git metadata, build
argument, or build credential is needed. The root `.dockerignore`
admits only module records, Go source, the configuration example, and license;
reference archives, `.env`, `.git`, and harness settings are excluded.

The resulting image runs the controller as UID/GID `65532`. It inherits the
controller entry point, CA certificates, health check, and state directory, uses
the adapter's configuration example by default, and presets
`IXLABS_ADAPTER_COMMAND` to `["/opt/adapters/grc-adapter-ixlabs"]`. The controller
and adapter execute from the immutable image. `/data` contains only controller
state and can be mounted with `noexec`; no executable is copied there at startup.
Supply real configuration and secrets before running the service.

Image labels identify the adapter's source, URL, description, and version.
Commit-revision and creation-time labels are empty for source builds. The
adapter's implementation revision reports its source fingerprint and SDK version.

Retained runners with tagged images also require HTTPS registry access from the
adapter host for anonymous digest checks. The adapter does not use Docker
credential files or helpers. Image downloads run on the playground's Docker
host. Private or unreachable registries permit cached startup and report the
refresh failure through the existing diagnostics.

Make and Docker embed the same adapter source digest and SDK module version in
the reported adapter revision. The source digest covers the adapter's module
records and non-test Go source. It does not require `.git` or the SDK's source
checkout. See [build metadata](../README.md#build-and-configure).

Run `make smoke` to build and exercise the combined image with a read-only root,
non-root execution, no network, and `noexec` state storage. It also checks the
packaged adapter's build identity. This fixture uses temporary state; production
deployments need a persistent volume. Publish the reviewed combined image to the
registry used by your controller host.

## Docker Compose

```sh
cp controller.example.json controller.json
cp .env.example .env
```

Edit both files with your actual profile ID, GitLab project ID, registered runner
ID (`runner_id` from the GitLab UI), tags, and credentials. The ID must belong to
the same runner as the configured `glrt-` token. Use different GitLab API and
runner authentication tokens.
Keep `.env` private and untracked. Set `ADAPTER_LIFECYCLE` to the same explicit
lifecycle as the controller provider. The example already maps optional
`ADAPTER_ENDPOINT` and `ADAPTER_PROTOCOL_VERSION` to the adapter; only mapped
child variables are available. The command JSON is quoted so `.env` can also be
sourced by a shell without removing its JSON string quotes.

Compose builds the same root Dockerfile directly. From the adapter root:

```sh
docker compose --env-file .env -f deploy/compose.yaml config --quiet
docker compose --env-file .env -f deploy/compose.yaml up -d --build
```

The explicit `--env-file` is relative to the shell's working directory; Compose
service paths remain relative to `deploy/compose.yaml`.

Compose mounts one persistent controller state volume and the private JSON config.
It exposes the controller locally on port 3000, drops capabilities, and uses a
read-only root filesystem. Put an HTTPS reverse proxy in front of its webhook when
hosting remotely. Run one active controller for each state file.

## Other application hosts

Deploy the combined image with HTTP ingress to `PORT` (default 3000), one durable
volume at `/data`, and `STORAGE_DIR=/data`. Set `CONTROLLER_CONFIG_JSON` from the
private example or mount the configuration at the configured controller path.
Inject the `.env.example` variable names through the host's secret settings. The
image already sets the adapter command. Use a read-only root filesystem and give
UID/GID `65532` write access to the persistent state volume. Allow at least
`request_timeout + 30s` for graceful shutdown; Compose provides 90 seconds with
the default timeout. Use `/healthz` for
liveness; provider failures and rate limits must not cause restart loops.

The controller owns scheduling, durable identity/lifecycle pins, provider backoff,
and uncertain-operation recovery. The adapter owns no daemon, listener, persistent
database, or periodic work. It exits after each protocol operation. See the
controller's [deployment documentation](https://github.com/javulticat/gitlab-runner-controller/blob/main/docs/deployment.md)
for backups and single-owner startup. Controller hosting is independent of the
provider that hosts runner playgrounds.

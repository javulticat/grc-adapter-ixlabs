# iximiuz Labs adapter for GitLab Runner Controller

A separate adapter executable for the generic
[GitLab Runner Controller](https://github.com/javulticat/gitlab-runner-controller).
It owns the Labs MCP protocol, Docker runner runtime, remote paths, and controller
deployment recipes. It implements the controller's shared provider protocol.
Licensed AGPL-3.0-only; see [LICENSE](LICENSE).

## Lifecycle

Select one lifecycle explicitly for each configured provider account:

| Mode | Demand | Idle | Runner manager identity |
| --- | --- | --- | --- |
| `retained` | Create, persist, or restart a kept playground | Drain, then stop | Preserves `/opt/gitlab-runner-controller/config/.runner_system_id` |
| `disposable` | Create and bootstrap a fresh playground | Drain, then destroy with confirmation | Fresh manager for each resource |

Disposable mode never calls `persist_play`, `stop_play`, or `restart_play`.
Retained mode rejects destruction. Mode is an operator choice and is never
inferred from token permissions, account tier, or a failed operation.

Disposable capability does not establish account entitlement. As checked on
November 12, 2026, the [Basic plan](https://labs.iximiuz.com/pricing) permits one
playground concurrently and one hour of total daily playtime, uses ephemeral disks,
and limits outbound access. A free account may be unable to use a selected
template, pull a runner/job image, or reach your GitLab server. Verify these
capabilities for your account before scheduling CI. The daily reset timezone is
not assumed. Keep `max_running` at one for that plan; the controller does not bypass
provider limits or keep disposable resources running to avoid a quota.

## Build and configure

Use the Go version declared in [go.mod](go.mod) or newer. Only this repository
needs to be checked out:

```sh
make build
cp .env.example .env
```

The canonical module paths are `github.com/javulticat/grc-adapter-ixlabs` and
`github.com/javulticat/gitlab-runner-controller`. The adapter imports the SDK as
`github.com/javulticat/gitlab-runner-controller/pkg/provider` and does not import
controller `internal` packages. The published SDK dependency is pinned in
`go.mod` and verified by `go.sum`; no workspace or local replacement is required.
Make and CI disable workspace mode so checks use that published dependency.
Ordinary `go mod tidy` and standalone builds work from this checkout.

Make and Docker embed an implementation revision containing a reproducible
SHA-256 digest of the adapter's module files and non-test Go source, followed by
the SDK module version. Both build paths produce the same source identity
without Git metadata or revision arguments. Credentials, reference archives,
tests, and coverage output are excluded. Plain `go build` can use clean VCS
metadata or a cached executable digest, together with the SDK version. A changed
implementation changes the controller's operation revision without changing its
account ownership key.

Provide these environment variables to the child process:

| Variable | Meaning |
| --- | --- |
| `ADAPTER_TOKEN` | Access token with `account:read`, `playground:read`, and `playground:write` |
| `ADAPTER_ACCOUNT_ID` | Exact linked profile ID, prefixed `github:`, `gitlab:`, or `google:` |
| `ADAPTER_LIFECYCLE` | Required `retained` or `disposable` |
| `ADAPTER_ENDPOINT` | Optional HTTPS MCP endpoint; defaults to `https://labs.iximiuz.com/mcp` |
| `ADAPTER_PROTOCOL_VERSION` | Optional MCP protocol version; defaults to `2025-11-25` |

[Labs MCP](https://labs.iximiuz.com/labs-mcp) documents token creation and scopes.
Choose the canonical linked profile ID returned by `get_my_profile`, not a login
name, email address, token digest, or an invented native account ID. A profile can
have multiple linked IDs. The canonical identity uses the first nonempty field in
this fixed order: `githubProfileId`, `gitlabProfileId`, `googleProfileId`, with its
matching `github:`, `gitlab:`, or `google:` prefix. An alternate linked ID is rejected
so aliases cannot split capacity accounting. Every protocol request verifies the
canonical identity before its operation. A mismatch or missing profile blocks
mutation. Linking or unlinking accounts can change that identity and requires an
explicit ownership audit and controller rebinding before operation resumes.
Endpoint scope is a
deterministic hash of the normalized endpoint, independent of token rotation.

`./bin/grc-adapter-ixlabs check` validates environment syntax locally. It prints no
credentials and makes no network requests. A protocol `describe` request performs
read-only account verification. Neither check creates a playground.

See [controller.example.json](controller.example.json) for the controller binding.
Its `environment` object maps each child variable to a source environment variable
available to the controller; values are names, never literal secrets.
`IXLABS_ADAPTER_COMMAND` contains a JSON argument array, for example
`["/opt/adapters/grc-adapter-ixlabs"]`. Replace the example profile ID in both the
controller configuration and secret environment. To use retained mode, set the
provider lifecycle and `ADAPTER_LIFECYCLE` to `retained` together.

## Compute and runtime settings

Pool `options` are decoded by this adapter:

| Key | Default | Meaning |
| --- | --- | --- |
| `playground` | `docker` | Official Docker playground or an explicitly selected custom template |
| `machine` | `docker-01` | Machine containing Docker Engine |
| `prebuilt` | `false` | Template already contains the selected runner image |
| `image_pull_task` | `init_pull_runner_image` unless prebuilt | Task to wait for before starting the manager |

For normal playgrounds, creation installs a token-free init task that pulls the
runner image with a 240-second limit. Later configure requests first inspect the
exact selected local image. An available image permits configuration even when
creation tasks no longer exist after a retained restart. If the image is absent,
configure requests observe task state;
they do not hold a 45-second shell request open for image downloads. An absent
expected task fails with a template/configuration error. Unknown task states
remain pending under the controller's readiness deadline; explicit failure blocks startup. A completed
task permits a startup attempt, and Docker must still verify the image and running
manager. A retained resource selecting a new image starts a token-free detached
pull and polls it across configure requests before writing configuration or
launching the manager. The host needs `nohup`, `flock`, and `timeout`; a kernel lock
prevents duplicate pulls, and each attempt has a 240-second limit. Failed pulls
report an error and retry on a later configure request. For a prebuilt template,
set `prebuilt: true`; optionally select an
existing initialization task with `image_pull_task`. That template must contain
Docker Engine and the selected image on the configured machine. No personal
playground or image is hardcoded.

At each retained manager start, a tagged `runner.image` is checked against the
registry with a manifest `HEAD` request. An unchanged digest downloads no image
and consumes no Docker Hub pull quota. A changed digest uses the same detached
pull worker before configuration and launch, updates the local tag, and launches
the verified local image ID. A running manager is never refreshed or interrupted;
updates apply at its next start. Digest-pinned references skip the registry check,
and disposable bootstrap keeps its normal pull behavior.

Registry checks use anonymous HTTPS access from the adapter host, including
anonymous token exchanges for public images. They do not read Docker credentials
or run credential helpers. The playground performs image downloads. A private or
unreachable registry reports a refresh failure and permits startup on an available
cached image. The next configure request confirms the running manager. Docker
inspection and ownership failures still block startup.

After the new manager starts, cleanup removes recorded previous image IDs that
have no running or stopped containers and no remaining local tags. Images still
in use are kept for another cleanup attempt at a later start. Cleanup errors use
the existing diagnostics and preserve the pending image IDs for retry. See
[runtime and recovery details](docs/runtime.md).

Set a top-level `runner` object for settings shared by all pools. To use a
different runner manager image in a pool, set `runner.image` on that pool. The
controller merges `runner` by top-level key and sends each pool's effective
settings in `RunnerSpec.Options`. Omitted pool keys inherit shared values. To use
the adapter default for a key even when a shared value exists, set that key to
`null` in the pool's `runner` object. Keys omitted at both levels also use the
adapter defaults below.

| Key | Default |
| --- | --- |
| `image` | Official `gitlab/gitlab-runner:alpine-v19.5.3`, pinned by manifest digest |
| `executor` | `docker` |
| `job_image` | Official Alpine, pinned by manifest digest |
| `shell_user` | `gitlab-runner` |

Exact digests live in [runtime.go](internal/ixlabs/runtime.go). Docker jobs are
unprivileged, use pull policy `always`, and do not receive the host Docker socket.
The trusted runner manager has the socket mounted so it can launch job containers.
For trusted shell jobs, select `executor: shell` and a maintained image containing
the specified user, home directory, shell, and required build tools. Shell jobs
share that manager's filesystem and user.

Retained shell managers mount an owned named Docker volume at that user's home.
Docker resolves the user's numeric UID, GID, and canonical home in the selected
image; inherited `HOME` overrides are removed during the account probe.
The volume survives manager container recreation and playground stop/resume.
It stays on the playground's Docker host; destroying or losing that host also
loses the volume. Disposable managers do not keep a reusable home volume.

Runner tokens appear only in transient protocol input and a root-owned remote
`config.toml` uploaded with mode `0600` into a directory with mode `0700`. They do
not appear in startup tasks or shell commands. A retained resource keeps its
configuration directory and `.runner_system_id` across stop/resume. See the
[runtime and recovery details](docs/runtime.md).

## Validation and deployment

```sh
make check
make vuln
make container
make smoke
```

Checks use local HTTP/TLS fixtures and fakes only. They cover account mismatches,
rate limits, bounded/redacted transport, SSE, lifecycle acknowledgments, init task
waiting, shell failure handling, runtime TOML, safe outbound command/file payloads,
and the actual adapter subprocess. Failures expose fixed operation and reason
codes through the controller protocol, including MCP HTTP/JSON-RPC/Cloudflare
diagnostics and runner command stages with numeric exit codes. Response bodies,
command output, and secrets remain private.
No authenticated live API calls or cloud mutations are part of the test suite.
The current inventory and startup-file contracts were independently checked
against public primary sources; see [API evidence](docs/runtime.md#api-evidence).

The [CI workflow](.github/workflows/ci.yml) runs on pushes and pull requests and
also supports manual and reusable invocation. It checks out only this repository,
downloads the published SDK, and runs Go checks, workflow linting, vulnerability
analysis, and the combined image build and smoke test. No SDK checkout settings
or build credentials are required. The smoke test uses local fixture credentials
with networking disabled and mounts state storage with `noexec`; it requires
Bash, Docker, Go, and jq.

The adapter is a short-lived child executable, not an HTTP service or sidecar.
The root Dockerfile builds a controller image containing the static adapter.
See the [deployment recipes](docs/deployment.md) for Compose and other hosts.
Reference ZIPs live under ignored `reference/` and are not build inputs.

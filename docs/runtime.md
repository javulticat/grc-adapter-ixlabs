# Runtime and recovery

## Protocol boundaries

The command uses `provider.Serve` from the controller SDK to process one version 1
JSON request from stdin and return one bounded JSON response on stdout. It emits
only fixed diagnostic text on stderr for malformed input. Wire errors contain
typed categories, retry timing, explicit no-side-effect evidence, and optional
public diagnostics, never raw HTTP bodies, provider command output, tokens, or
remote configuration.
JSON-RPC protocol rejections `-32600`, `-32601`, and `-32602` prove that dispatch
did not occur and carry no-side-effect evidence. Tool failures, including quota
text, do not establish that evidence; network failures and server errors during
creation remain uncertain.

Transport diagnostics name the actual failing MCP tool, such as
`run_shell_command`, even when the controller operation is `configure`. The
diagnostic includes the observed `http_status`, including HTTP 200 for JSON-RPC
and tool-result failures; connection failures have no HTTP status. A verified
numeric JSON-RPC error code becomes `JSONRPC_<signed integer>`. Missing, malformed,
or uncorrelated codes are omitted.

Adapter-side validation and result checks also return fixed operation and reason
codes. A rejected runner specification reports `runtime` / `InvalidRunnerSpec`
without an HTTP status. A successful MCP response whose command failed reports
HTTP 200 and a stage plus its numeric exit code, for example:

```text
call=run_shell_command http_status=200 code=RunnerStartup_Exit20
```

Health, drain, image inspection/preparation, and configuration-directory failures
use the same stage/exit format. Command timeouts and missing statuses report
`CommandTimedOut` and `ExitStatusMissing`. Image-pull task failures identify
`get_play_tasks` and include an exit code when available. Invalid inventory,
unconfirmed lifecycle operations, and unconfirmed file writes have fixed reason
codes as well. These codes contain no output, configured values, resource IDs, or
remote messages. Existing pending results, error kinds, retry delays, and
side-effect guarantees are preserved; a failed startup never proves no mutation
occurred.

Retained tagged-image checks also report fixed diagnostics. A registry failure
reports `registry_head` / `RunnerImageRefreshFailed`, with an HTTP status when
available. A failed detached refresh reports
`run_shell_command` / `RunnerImageRefresh_Exit30`. If the cached image remains
usable, the adapter starts the runner before returning that transient diagnostic.
The configure response remains unready because the protocol attaches diagnostics
to errors; the next configure request confirms the running manager without
another registry check. Cleanup failures after startup report
`run_shell_command` / `RunnerImageCleanup_Exit<N>` and retain the pending image
IDs for a later start. A launch failure takes precedence over refresh and cleanup
diagnostics. No registry response body, URL, credential, or image reference enters
these errors.

Recognized HTTP 403 responses can carry fixed `CloudflareChallenge`,
`CloudflareFirewallBlock`, or `Cloudflare1020` codes. Challenge detection uses
`cf-mitigated: challenge`. Block-page detection is best effort: it requires
Cloudflare proxy evidence and fixed recognizable page markers within a 32 KiB
body limit. Proxy headers alone never prove a firewall block. Custom pages,
oversized pages, and unreadable bodies fall back to the HTTP status. Body text,
header values, and Ray IDs never enter the diagnostic. Diagnostic metadata does
not change error categories, backoff, or side-effect evidence.

MCP calls use stateless JSON-RPC `tools/call` with protocol `2025-11-25`, bearer
authentication, `Accept: application/json, text/event-stream`, and matching
`Mcp-Method`/`Mcp-Name` headers. Request IDs must match responses. Both structured
content and JSON text content are supported. Multiline SSE data is decoded with
size bounds; duplicate or missing response IDs fail. Credential-bearing redirects
are never followed. Every HTTP body is capped at 4 MiB.

`get_my_profile` uses `{}` arguments and the `account:read` scope. The canonical
identity takes the first nonempty linked ID in fixed `githubProfileId`,
`gitlabProfileId`, `googleProfileId` order with the matching namespace. Profiles
can contain multiple linked IDs; alternate aliases are rejected so one account
cannot split its capacity limit across provider entries. The configured canonical
ID is verified before each SDK operation. Missing, unknown, or mismatched identity
returns `invalid` before mutations. Linking or unlinking a higher-precedence
identity can require an explicit ownership audit and controller rebinding.
Transport errors and 429s
retain their categories; 429 includes bounded `Retry-After` or `RateLimit-Reset`
timing for the controller's account backoff. Profile IDs identify the account;
credentials are not identities.

`list_plays(all:false)` returns current running and kept stopped resources.
Destroyed historical rows from `all:true` are excluded. Inventory requires unique
nonempty IDs and explicit power states. A stopped playground is not proof of
destruction. This adapter advertises that omission from a later complete current
inventory can confirm destruction after the controller durably requested it.
Omission outside that state leaves ownership unknown in the controller.
The current result schema permits only the top-level `plays` field. Any extra
result metadata fails closed, including cursors or incomplete-result markers,
so a future paginated response cannot be treated as a complete inventory.

`destroy_play` sends `{playId, confirm:true}` and requires `ok:true` with the exact
`playId`. Retained `persist_play` and `stop_play` also require matching IDs, and
`restart_play` must return the requested ID. A lost start response remains
uncertain; automatic creation replay is unsafe. Network/server failures during
destroy also remain uncertain. The controller keeps the durable destruction
intent and resolves it with fresh inventory. Definite HTTP rejection carries
no-side-effect evidence; it never turns an ambiguous network outcome into a
safe creation retry.

## Bootstrap and drain

The selected Docker playground must expose Docker Engine on the configured
machine. A token-free creation init task pulls the selected runner image.
Configure first verifies the exact selected image locally. If it is already
available, configuration and launch can proceed without creation task history,
including after a retained playground restarts. A failed image inspection requires
a successful image-list query to establish absence; a daemon query failure or a
listed but uninspectable image blocks startup. If the image is absent, configure
waits for the creation task before preparing it or uploading configuration.
Unknown task statuses remain pending.
`completed` alone does not prove readiness: startup and Docker inspection must
still succeed. Custom prebuilt templates can skip the creation pull explicitly.
An absent expected image-pull task returns an error so an incompatible template
cannot reserve capacity indefinitely while appearing to bootstrap normally.

Before writing configuration, every stopped manager also verifies the currently
selected image. A missing image starts a detached token-free pull and leaves
configuration pending. `nohup`, `flock`, and `timeout` are required on the Docker
host. A per-image kernel lock permits only one pull worker at a time, releases
after a worker exits or the host restarts, and allows recovery from interrupted
pulls. Each worker has a 240-second limit and writes private completion/failure
markers and diagnostic output under `/opt/gitlab-runner-controller/image-pulls/`.
Later calls inspect the exact image again; a completed marker alone never permits
startup. Failed attempts report an error while starting another bounded attempt.
This also prepares image changes on retained resources whose original creation
task pulled a previous image. The existing stopped manager remains intact while
preparation is pending; the launcher uses the new selected image after verification.

For retained managers using a tag, including an implicit `latest`, startup also
resolves the tag's current manifest digest from the adapter host. Checks are
anonymous, including standard anonymous Bearer token exchanges for public images.
The adapter does not read Docker configuration or execute credential helpers.
Private registries that require credentials report refresh failure and permit
cached startup. Registry checks require HTTPS, including token endpoints, and
never downgrade to HTTP. The check has a ten-second deadline within the
operation's deadline.

The client requests manifests only with `HEAD`; it never falls back to a manifest
`GET`. It accepts both image and multi-platform index manifests and compares the
returned digest with the local image's `RepoDigests`, rather than its unrelated
configuration ID. Unchanged tags need no image download or pull. Docker documents
that [manifest HEAD checks do not consume its pull limit](https://docs.docker.com/docker-hub/usage/pulls/#view-pull-rate-and-limit).

A changed or unrecorded local digest starts the detached worker with the resolved
digest, so a later tag change cannot alter the download. The worker updates the
configured local tag after pulling, then verifies its recorded digest. Per-digest
completion and failure markers share a per-image lock to serialize workers even
if the tag moves while a pull is pending. Configuration stays pending until the
image is verified, and the launcher captures its local image ID for all probes
and launch. A matching digest from another repository remains usable without
another pull. No image refresh runs for an already running manager, even when a
newer image is available.
Digest-pinned references, including `tag@digest`, skip this check entirely.

Before pulling a replacement, the worker records the previous local image ID
under the configured image's private `obsolete-images/` directory. After the
new manager starts and the old manager container has been removed, cleanup uses
the same per-image lock to remove those recorded images. An image is preserved
while any running or stopped container uses it, another local tag keeps it, or
it remains the current cached image. Deferred IDs survive restarts and are
retried at later manager starts, including after additional tag updates.
Docker removal uses `--no-prune` without force; a concurrent container creation
can therefore prevent deletion. Cleanup removes repository digest references
when available and confirms the image ID is absent before clearing its record.
Successful untagging alone does not establish deletion. Lookup and removal
failures report a fixed diagnostic and keep the ID for retry. Cleanup targets recorded replaced images;
it leaves unrelated images and retained home volumes intact.

If registry resolution or the detached refresh fails, an available cached image
can still start and the configure result reports the diagnostic described above.
The failed refresh does not leave a replacement pull running alongside that
fallback. A future manager start retries freshness checks. Docker daemon,
inspection, ownership, and retained home compatibility failures still block
startup. If no cached image exists, normal bootstrap and pull readiness apply;
a registry failure cannot manufacture readiness.

Remote commands run as root because they create a private configuration directory
and operate Docker. A failed `docker ps` or `docker inspect` stops the shell before
absence can be treated as health or completed drain. Existing manager containers
must carry the expected owner label. A running manager must also carry the expected
revision label during configuration. A foreign container is never removed.

The manager mounts `/opt/gitlab-runner-controller/config` at `/etc/gitlab-runner`.
Only `config.toml` is rewritten; retained `.runner_system_id` survives. Configuration
upload uses `write_file` with `user:root`, mode `0600`, and the service's 46,080-byte
content limit. No `owner` argument is sent. Config files use a real TOML encoder.
Runner tokens are not embedded in remote shell commands, init tasks, or image names.

Retained shell managers also mount an owned named Docker volume at the selected
user's home. Its stable name derives from the runner owner and shell user, so
manager and adapter revisions do not change the home volume. A temporary,
network-isolated, read-only Docker container runs as the selected `shell_user`
with an overridden shell entry point. The probe removes host and image `HOME`
overrides so Docker resolves the home for that account, then reads numeric UID/GID
with `id` and verifies the canonical home. This avoids account-database paths in
MCP commands that can trigger firewall blocks. The home must exist, and a separate
probe with the home volume mounted verifies write access as the resolved UID/GID.
Docker populates an empty
volume from the image's home directory when mounting it. Existing nonempty
volumes keep their contents across manager recreation. If a job or operator
empties the entire home, Docker can populate it with image defaults again on the
next mount. See [Docker's volume population behavior](https://docs.docker.com/engine/storage/volumes/#mounting-a-volume-over-existing-data).

Before removing a stopped manager, the adapter verifies that it mounts the exact
expected home volume with write access. Volume owner, purpose, user, home path,
UID/GID, and local-driver settings must also match. Foreign volumes, incompatible
image homes, and existing managers without the expected mount fail before
container removal. Back up the home and plan an explicit transition when changing
the image user's identity or home layout; no automatic migration or ownership
rewrite is performed.

This volume is on the playground's Docker host, separate from the controller's
`/data` state volume. Manager container recreation and retained stop/resume keep
its contents. Destruction or loss of the playground also loses its local volumes.
Disposable managers and Docker-executor managers do not create a reusable shell
home volume.

Drain sends SIGQUIT to the verified manager, then waits across later calls until
it stops. [GitLab Runner documents SIGQUIT](https://docs.gitlab.com/runner/commands/)
as graceful shutdown that stops taking jobs and waits for active jobs. Only then
may the controller stop a retained resource or destroy a disposable one. Provider
lifetime expiration and external infrastructure failures can still interrupt jobs.

## Operator recovery

Creation passes a token-free ownership file in the original `start_play` request.
The provider installs `/opt/gitlab-runner-controller/ownership.json` on the selected
machine before boot with owner `root` and mode `600`. It records schema version,
durable controller operation ID, runner name, canonical account identity, endpoint
scope, and adapter implementation revision. The content is JSON startup-file data,
so shell characters in identifiers are never executed. No runner or API token is
included. This file remains available even when the start response is lost, if
the provider created the host and installed its startup files.

Inspect bootstrap task details and manager logs directly in the provider console;
those diagnostic bodies are deliberately absent from the controller protocol.
Use the safe MCP tool/status/code in controller status and logs to identify the
failing remote call before inspecting private provider details.
If creation becomes uncertain, stop the controller and follow its `resolve-create`
procedure using an independently verified resource ID or verified absence. In the
provider console, inspect the ownership file on each candidate host. Match the
operation ID to the pending controller intent and verify runner name, account,
scope, machine, and provider-reported resource ID before resolving creation. The
provider assigns its resource ID after the request is sent; the startup marker
does not invent or predict that ID. Preserve the marker and the independently
reported ID together as audit evidence. A missing marker or a matching template,
creation time, or image is insufficient for adoption. Do not bind an unrelated
playground to release a reservation or automatically replay an uncertain start.

Use a fresh complete inventory to resolve a requested destroy whose response was
lost. Do not infer destruction from `get_play.running:false`, a transient 404,
missing profile permission, or a failed list request. Do not change lifecycle,
account identity, endpoint, or compute machine for live handles. Token rotation
within the verified account keeps its identity and scope.

The maintained implementation is based on the extracted production adapter plus
the supplied free lifecycle reference. Ignored source ZIPs are reference material;
neither archived deployment settings nor personal images are required at runtime.

## API evidence

On November 12, 2026, an unauthenticated, read-only `tools/list` request to the
[official MCP endpoint](https://labs.iximiuz.com/mcp), using protocol `2025-11-25`,
returned the following declared contracts. No profile, inventory, authenticated,
or mutation tool was invoked during this audit.

- `list_plays` describes its default as current running and stopped-but-kept plays;
  `all:true` includes recent destroyed plays. Its only input is optional `all`.
  Its output is an object containing `plays`, with `additionalProperties:false`.
  There are no cursor, page, limit, count, continuation, or truncation fields.
  The `tools/list` response itself had no continuation cursor.
- `start_play` accepts `startupFiles` entries with `path`, `content` or `source`,
  `mode`, `owner`, `append`, and `machines`. The item schema is otherwise open.
  Its optional `initTasks` is a map of task names to task definitions.

The [official MCP toolbox](https://labs.iximiuz.com/labs-mcp) lists these tools.
The [startup-file documentation](https://labs.iximiuz.com/docs/custom-playgrounds/init-tasks)
states that files are injected before boot and missing parent directories are
created. Entries need `append:true` or explicit owner and mode; mode omits the
leading zero. The [manifest reference](https://labs.iximiuz.com/docs/custom-playgrounds/manifest-reference)
documents the init task fields used here. The
[official client implementation](https://github.com/iximiuz/labctl/blob/main/api/plays.go)
also exposes nonpaginated play listing and separately merges persistent plays.

These sources establish the published API contract, not a certificate of backend
behavior. Disposable omission confirmation relies on that current-list contract.
An incompatible response schema or failed list request cannot confirm absence.

#!/usr/bin/env bash
set -euo pipefail

image=${1:-gitlab-runner-controller-ixlabs:local}
root_dir=$(cd "$(dirname "$0")/.." && pwd)
smoke_dir=$(mktemp -d "${TMPDIR:-/tmp}/ixlabs-container-smoke-XXXXXXXX")
container="ixlabs-smoke-$(date -u +%Y%m%dT%H%M%S)-$$"
admin_token=fixture-admin-00000000000000000000000000
client_image=alpine@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

cleanup() {
  result=$?
  if [ "$result" -ne 0 ]; then
    docker logs "$container" >&2 || printf '%s\n' 'Container logs unavailable.' >&2
  fi
  if docker container inspect "$container" >/dev/null 2>&1; then
    docker rm -f "$container" >/dev/null
  fi
  for artifact in "$smoke_dir"/*; do
    if [ -f "$artifact" ]; then rm "$artifact"; fi
  done
  rmdir "$smoke_dir"
  exit "$result"
}
trap cleanup EXIT
trap 'printf "Smoke check failed at line %s.\n" "$LINENO" >&2' ERR

config=$(jq -c '.gitlab_url="https://127.0.0.1:1" | .providers.labs.identity="github:fixture"' "$root_dir/controller.example.json")
docker run -d --name "$container" --read-only --network none --cap-drop ALL \
  --security-opt no-new-privileges:true \
  --tmpfs /data:rw,noexec,nosuid,nodev,size=16777216,uid=65532,gid=65532,mode=0700 \
  -e "CONTROLLER_CONFIG_JSON=$config" -e GITLAB_API_TOKEN=fixture-api-token \
  -e GITLAB_WEBHOOK_SECRET=fixture-webhook-000000000000000000000000 \
  -e "ADMIN_TOKEN=$admin_token" \
  -e ADAPTER_ENDPOINT=https://127.0.0.1:1 -e ADAPTER_TOKEN=fixture-provider-token \
  -e ADAPTER_PROTOCOL_VERSION=2025-11-25 \
  -e ADAPTER_ACCOUNT_ID=github:fixture -e ADAPTER_LIFECYCLE=disposable \
  -e GITLAB_RUNNER_LINUX_TOKEN=glrt-fixture-linux "$image" >"$smoke_dir/container-id"

healthy=false
for _ in {1..50}; do
  if docker exec "$container" /usr/local/bin/gitlab-runner-controller healthcheck >/dev/null 2>&1; then
    healthy=true
    break
  fi
  sleep 0.1
done
test "$healthy" = true
test "$(docker exec "$container" /usr/local/bin/gitlab-runner-controller version)" = v0.1.1
test "$(docker inspect -f '{{.Config.User}}' "$container")" = 65532:65532
test "$(docker inspect -f '{{.HostConfig.ReadonlyRootfs}}' "$container")" = true
test "$(docker inspect -f '{{index .HostConfig.Tmpfs "/data"}}' "$container")" = rw,noexec,nosuid,nodev,size=16777216,uid=65532,gid=65532,mode=0700
docker inspect -f '{{json .Config.Labels}}' "$container" >"$smoke_dir/labels.json"
jq -e '
  .["org.opencontainers.image.source"] == "https://github.com/javulticat/grc-adapter-ixlabs" and
  .["org.opencontainers.image.url"] == "https://github.com/javulticat/grc-adapter-ixlabs" and
  .["org.opencontainers.image.description"] == "GitLab Runner Controller bundled with the iximiuz Labs hosting adapter" and
  .["org.opencontainers.image.version"] == "v0.1.1" and
  .["org.opencontainers.image.revision"] == "" and
  .["org.opencontainers.image.created"] == ""
' "$smoke_dir/labels.json" >/dev/null
docker inspect -f '{{json .Config.Env}}' "$container" >"$smoke_dir/environment.json"
jq -e 'index("IXLABS_ADAPTER_COMMAND=[\"/opt/adapters/grc-adapter-ixlabs\"]") != null' "$smoke_dir/environment.json" >/dev/null
docker exec "$container" /usr/local/bin/gitlab-runner-controller check-config
docker exec "$container" /opt/adapters/grc-adapter-ixlabs check
docker run --rm --read-only --network "container:$container" --cap-drop ALL \
  --security-opt no-new-privileges:true --user 65532:65532 --entrypoint wget "$client_image" \
  -qO- -T 5 --header="Authorization: Bearer $admin_token" \
  http://127.0.0.1:3000/status >"$smoke_dir/status.json"
jq -e '.state.version == 1 and .state.controller_id == "runner-controller"' "$smoke_dir/status.json" >/dev/null
if grep -q 'fixture-.*token' "$smoke_dir/status.json"; then
  printf '%s\n' 'State contains a fixture credential.' >&2
  exit 1
fi

docker cp "$container:/opt/adapters/grc-adapter-ixlabs" "$smoke_dir/adapter"
go version -m "$smoke_dir/adapter" >"$smoke_dir/build-info"
revision=$(cd "$root_dir" && GOWORK=off go run ./cmd/buildrevision)
# Trimpath builds omit linker flags from Go's build settings.
LC_ALL=C grep -aF "$revision" "$smoke_dir/adapter" >/dev/null
sdk_version=$(cd "$root_dir" && GOWORK=off go list -m -f '{{.Version}}' github.com/javulticat/gitlab-runner-controller)
grep -F "$(printf 'github.com/javulticat/gitlab-runner-controller\t%s\t' "$sdk_version")" "$smoke_dir/build-info" >/dev/null

docker stop --time 90 "$container" >/dev/null
test "$(docker inspect -f '{{.State.ExitCode}}' "$container")" = 0
printf '%s\n' 'Combined image smoke test passed with a read-only root and noexec state storage.'

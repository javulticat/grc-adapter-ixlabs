package ixlabs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
)

type RuntimeOptions struct {
	Image     string `json:"image"`
	Executor  string `json:"executor"`
	JobImage  string `json:"job_image"`
	ShellUser string `json:"shell_user"`
}

var shellUser = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

func runtimeOptions(raw json.RawMessage) (RuntimeOptions, error) {
	options := RuntimeOptions{
		Image:    "gitlab/gitlab-runner:alpine-v19.5.3@sha256:25adb59339aebbee89050b2d3fd0d193a30c1860c70fd4d98d1c8b1e154914a3",
		Executor: "docker", JobImage: "alpine@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf", ShellUser: "gitlab-runner",
	}
	if len(raw) > 0 {
		if err := decodeStrict(raw, &options); err != nil {
			return options, invalid("runtime", "InvalidRuntimeOptions", "invalid runner options")
		}
	}
	if !singleLine(options.Image) || !singleLine(options.JobImage) || !shellUser.MatchString(options.ShellUser) || (options.Executor != "docker" && options.Executor != "shell") {
		return options, invalid("runtime", "InvalidRuntimeOptions", "invalid runner runtime settings")
	}
	return options, nil
}

func validateRunner(spec provider.RunnerSpec) error {
	u, err := url.Parse(spec.GitLabURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !singleLine(spec.Name) || !singleLine(spec.Revision) || spec.Jobs < 1 || spec.Jobs > 64 || !strings.HasPrefix(spec.Token, "glrt-") || !singleLine(spec.Token) {
		return invalid("runtime", "InvalidRunnerSpec", "invalid runner specification")
	}
	return nil
}

func quote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

func inspectCommand(owner string, absent int, tail string) string {
	return fmt.Sprintf(`set -eu
CONTAINER=$(docker ps -aq --filter 'name=^/gitlab-runner-controller$')
if [ -z "$CONTAINER" ]; then exit %d; fi
test "$(docker inspect -f '{{index .Config.Labels "org.gitlab-runner-controller.owner"}}' "$CONTAINER")" = %s || exit 20
RUNNING=$(docker inspect -f '{{.State.Running}}' "$CONTAINER")
%s`, absent, quote(owner), tail)
}

func (p *Provider) Healthy(ctx context.Context, id string, raw json.RawMessage, owner string) (bool, error) {
	options, err := poolOptions(raw)
	if err != nil {
		return false, err
	}
	code, err := p.command(ctx, id, options.Machine, inspectCommand(owner, 10, `if [ "$RUNNING" = true ]; then exit 0; fi; exit 10`))
	if err != nil {
		return false, err
	}
	if code == 0 {
		return true, nil
	}
	if code == 10 {
		return false, nil
	}
	return false, toolExitError("run_shell_command", "RunnerHealth", code, "runner health or ownership check failed")
}

func (p *Provider) Drain(ctx context.Context, id string, raw json.RawMessage, owner string) (bool, error) {
	if err := p.mutation("drain", p.description.Lifecycle); err != nil {
		return false, err
	}
	options, err := poolOptions(raw)
	if err != nil {
		return false, err
	}
	code, err := p.command(ctx, id, options.Machine, inspectCommand(owner, 0, `if [ "$RUNNING" != true ]; then exit 0; fi
docker kill --signal SIGQUIT "$CONTAINER" >/dev/null
exit 10`))
	if err != nil {
		return false, err
	}
	if code == 0 {
		return true, nil
	}
	if code == 10 {
		return false, nil
	}
	return false, toolExitError("run_shell_command", "RunnerDrain", code, "runner drain failed; resource remains reserved")
}

func runnerConfig(spec provider.RunnerSpec) ([]byte, error) {
	options, err := runtimeOptions(spec.Options)
	if err != nil {
		return nil, err
	}
	runner := map[string]any{
		"name": spec.Name, "url": spec.GitLabURL, "token": spec.Token, "executor": options.Executor,
		"limit": spec.Jobs, "request_concurrency": spec.Jobs,
	}
	if options.Executor == "docker" {
		runner["docker"] = map[string]any{"image": options.JobImage, "privileged": false, "volumes": []string{"/cache"}, "pull_policy": "always"}
	}
	return toml.Marshal(map[string]any{"concurrent": spec.Jobs, "check_interval": 0, "shutdown_timeout": 1800, "runners": []map[string]any{runner}})
}

func (p *Provider) Configure(ctx context.Context, id string, raw json.RawMessage, spec provider.RunnerSpec) (bool, error) {
	if err := p.mutation("configure", p.description.Lifecycle); err != nil {
		return false, err
	}
	options, err := poolOptions(raw)
	if err != nil {
		return false, err
	}
	if err := validateRunner(spec); err != nil {
		return false, err
	}
	runtime, err := runtimeOptions(spec.Options)
	if err != nil {
		return false, err
	}
	code, err := p.command(ctx, id, options.Machine, inspectCommand(spec.Name, 10, `if [ "$RUNNING" != true ]; then exit 10; fi
test "$(docker inspect -f '{{index .Config.Labels "org.gitlab-runner-controller.revision"}}' "$CONTAINER")" = `+quote(spec.Revision)+` || exit 20
exit 0`))
	if err != nil {
		return false, err
	}
	if code == 0 {
		return true, nil
	}
	if code != 10 {
		return false, toolExitError("run_shell_command", "RunnerHealthCheck", code, "runner health check failed")
	}
	code, err = p.command(ctx, id, options.Machine, imageAvailabilityCommand(runtime.Image))
	if err != nil {
		return false, err
	}
	if code != 0 && code != 10 {
		return false, toolExitError("run_shell_command", "RunnerImageInspection", code, "runner image inspection failed; inspect the provider resource")
	}
	if code == 10 && options.ImagePullTask != "" {
		var result struct {
			Tasks []struct {
				Name     string `json:"name"`
				Status   string `json:"status"`
				Init     bool   `json:"init"`
				ExitCode *int   `json:"exitCode"`
			} `json:"tasks"`
		}
		if err := p.transport.call(ctx, "get_play_tasks", map[string]any{"playId": id}, &result); err != nil {
			return false, err
		}
		completed := false
		for _, task := range result.Tasks {
			if task.Name != options.ImagePullTask {
				continue
			}
			switch task.Status {
			case "success", "succeeded":
				completed = true
			case "completed", "failed", "error":
				if task.ExitCode != nil && *task.ExitCode != 0 {
					return false, toolExitError("get_play_tasks", "ImagePull", *task.ExitCode, "runner image pull failed; inspect the provider task")
				}
				if task.Status != "completed" {
					return false, toolResultError("get_play_tasks", "ImagePullFailed", "runner image pull failed; inspect the provider task")
				}
				completed = true
			default:
				return false, nil
			}
		}
		if !completed {
			return false, toolResultError("get_play_tasks", "ImagePullTaskMissing", "expected runner image pull task is missing; inspect the template and image_pull_task option")
		}
	}
	if code == 10 {
		code, err = p.command(ctx, id, options.Machine, imagePreparationCommand(runtime.Image, runtime.Image))
		if err != nil {
			return false, err
		}
		if code == 10 {
			return false, nil
		}
		if code != 0 {
			return false, toolExitError("run_shell_command", "RunnerImagePreparation", code, "runner image preparation failed; inspect the provider resource")
		}
	}
	refreshImage := p.description.Lifecycle == provider.Retained && !strings.Contains(runtime.Image, "@")
	var refreshErr error
	if refreshImage {
		target, failure := p.resolveImage(ctx, runtime.Image)
		if failure != nil {
			target = runtime.Image
			refreshErr = failure
		}
		code, err = p.command(ctx, id, options.Machine, imagePreparationCommand(runtime.Image, target))
		if err != nil {
			return false, err
		}
		switch code {
		case 0:
		case 10:
			return false, refreshErr
		case 30:
			refreshErr = toolExitError("run_shell_command", "RunnerImageRefresh", code, "runner started with its cached image after an image refresh failed; inspect the provider resource")
		default:
			return false, toolExitError("run_shell_command", "RunnerImagePreparation", code, "runner image preparation failed; inspect the provider resource")
		}
	}
	data, err := runnerConfig(spec)
	if err != nil {
		return false, diagnosticError(provider.Transient, "could not encode runner configuration", provider.Diagnostic{Operation: "runner_config", Code: "ConfigurationEncodingFailed"})
	}
	code, err = p.command(ctx, id, options.Machine, "set -eu\nmkdir -p /opt/gitlab-runner-controller/config\nchmod 700 /opt/gitlab-runner-controller/config")
	if err != nil {
		return false, err
	}
	if code != 0 {
		return false, toolExitError("run_shell_command", "ConfigurationDirectory", code, "could not create private runner configuration directory")
	}
	if err := p.write(ctx, id, options.Machine, "/opt/gitlab-runner-controller/config/config.toml", string(data), "0600"); err != nil {
		return false, err
	}
	code, err = p.command(ctx, id, options.Machine, launcher(spec, runtime, p.description.Lifecycle))
	if err != nil {
		return false, err
	}
	if code != 0 {
		return false, toolExitError("run_shell_command", "RunnerStartup", code, "runner startup failed; inspect the provider resource")
	}
	if refreshImage {
		code, err = p.command(ctx, id, options.Machine, imageCleanupCommand(runtime.Image))
		if err != nil {
			return false, err
		}
		if code != 0 {
			return false, toolExitError("run_shell_command", "RunnerImageCleanup", code, "runner started but replaced image cleanup failed; inspect the provider resource")
		}
	}
	if refreshErr != nil {
		return false, refreshErr
	}
	return true, nil
}

const imageIdentityScript = `valid_image_id() {
  case "$1" in sha256:*) ;; *) return 1 ;; esac
  HASH=${1#sha256:}
  test "${#HASH}" = 64 || return 1
  case "$HASH" in *[!0-9a-f]*) return 1 ;; esac
}
`

const imageAvailabilityScript = imageIdentityScript + `image_available() {
  if docker image inspect "$IMAGE" >/dev/null 2>&1; then return 0; fi
  REFERENCE=$IMAGE
  case "$IMAGE" in
    *@*) REFERENCE="*@${IMAGE##*@}" ;;
    *) case "${IMAGE##*/}" in *:*) ;; *) REFERENCE="$IMAGE:latest" ;; esac ;;
  esac
  IMAGES=$(docker image ls --all --quiet --filter "reference=$REFERENCE") || return 20
  if [ -n "$IMAGES" ]; then return 20; fi
  return 10
}
image_prepared() {
  if image_available; then :; else return $?; fi
  if [ "$TARGET" = "$IMAGE" ]; then return 0; fi
  LOCAL_DIGESTS=$(docker image inspect -f '{{range .RepoDigests}}{{println .}}{{end}}' "$IMAGE") || return 20
  case "
$LOCAL_DIGESTS
" in *"@${TARGET##*@}
"*) return 0 ;; esac
  return 10
}
`

func imageAvailabilityCommand(image string) string {
	return "set -eu\nIMAGE=" + quote(image) + "\n" + imageAvailabilityScript + "image_available\n"
}

const imagePullWorker = `set -eu
IMAGE=$1
DIRECTORY=$2
TARGET=${3:-$IMAGE}
CANDIDATES=${4:-$DIRECTORY/obsolete-images}
` + imageAvailabilityScript + `rm -f "$DIRECTORY/failed" "$DIRECTORY/complete"
if image_prepared; then
  : > "$DIRECTORY/complete"
  exit 0
else
  STATUS=$?
  if [ "$STATUS" != 10 ]; then : > "$DIRECTORY/failed"; exit 0; fi
fi
if [ "$TARGET" != "$IMAGE" ]; then
  if image_available; then
    if PREVIOUS_IMAGE=$(docker image inspect -f '{{.Id}}' "$IMAGE") &&
       valid_image_id "$PREVIOUS_IMAGE" &&
       mkdir -p "$CANDIDATES" && chmod 700 "$CANDIDATES" &&
       : > "$CANDIDATES/$PREVIOUS_IMAGE"; then :; else
      : > "$DIRECTORY/failed"
      exit 0
    fi
  else
    STATUS=$?
    if [ "$STATUS" != 10 ]; then : > "$DIRECTORY/failed"; exit 0; fi
  fi
fi
if timeout 240 docker pull "$TARGET" > "$DIRECTORY/output" 2>&1 &&
   { [ "$TARGET" = "$IMAGE" ] || docker tag "$TARGET" "$IMAGE" >> "$DIRECTORY/output" 2>&1; } &&
   image_prepared; then
  : > "$DIRECTORY/complete"
else
  : > "$DIRECTORY/failed"
fi
`

func imagePullDirectory(image string) string {
	digest := sha256.Sum256([]byte(image))
	return fmt.Sprintf("/opt/gitlab-runner-controller/image-pulls/%x", digest)
}

func imagePreparationCommand(image, target string) string {
	directory := imagePullDirectory(image)
	lock := directory + "/lock"
	candidates := directory + "/obsolete-images"
	if target != image {
		digest := sha256.Sum256([]byte(target))
		directory += fmt.Sprintf("/%x", digest)
	}
	return fmt.Sprintf(`set -eu
umask 077
IMAGE=%s
TARGET=%s
DIRECTORY=%s
%scommand -v nohup >/dev/null
command -v flock >/dev/null
command -v timeout >/dev/null
mkdir -p "$DIRECTORY"
chmod 700 "$DIRECTORY"
FAILED=0
exec 9>%s
if flock -n -E 10 9; then
  if image_prepared; then exit 0; else STATUS=$?; fi
  if [ "$STATUS" != 10 ]; then exit 20; fi
  if [ -f "$DIRECTORY/failed" ]; then
    if [ "$TARGET" != "$IMAGE" ]; then rm "$DIRECTORY/failed"; exit 30; fi
    FAILED=1
  fi
  nohup sh -c %s pull "$IMAGE" "$DIRECTORY" "$TARGET" %s 9>&9 </dev/null >/dev/null 2>&1 &
  if [ "$FAILED" = 1 ]; then exit 20; fi
  exit 10
else
  STATUS=$?
  if [ "$STATUS" = 10 ]; then exit 10; fi
  exit 20
fi
`, quote(image), quote(target), quote(directory), imageAvailabilityScript, quote(lock), quote(imagePullWorker), quote(candidates))
}

func imageCleanupCommand(image string) string {
	return "set -eu\numask 077\nIMAGE=" + quote(image) + "\nDIRECTORY=" + quote(imagePullDirectory(image)) + "\n" + imageIdentityScript + `CANDIDATES="$DIRECTORY/obsolete-images"
if [ ! -d "$CANDIDATES" ]; then exit 0; fi
exec 9>"$DIRECTORY/lock"
flock -n -E 10 9
CURRENT_IMAGE=$(docker image inspect -f '{{.Id}}' "$IMAGE") || exit 20
valid_image_id "$CURRENT_IMAGE" || exit 20
image_removed() {
  if docker image inspect "$PREVIOUS_IMAGE" >/dev/null 2>&1; then return 10; fi
  IMAGES=$(docker image ls --all --quiet --no-trunc) || return 20
  case "
$IMAGES
" in *"
$PREVIOUS_IMAGE
"*) return 20 ;; esac
}
for CANDIDATE in "$CANDIDATES"/*; do
  if [ ! -e "$CANDIDATE" ]; then continue; fi
  test -f "$CANDIDATE" || exit 20
  PREVIOUS_IMAGE=${CANDIDATE##*/}
  valid_image_id "$PREVIOUS_IMAGE" || exit 20
  if [ "$PREVIOUS_IMAGE" = "$CURRENT_IMAGE" ]; then continue; fi
  if TAGS=$(docker image inspect -f '{{range .RepoTags}}{{println .}}{{end}}' "$PREVIOUS_IMAGE"); then
    if [ -n "$TAGS" ]; then continue; fi
  else
    if image_removed; then :; else exit 20; fi
    rm "$CANDIDATE"
    continue
  fi
  CONTAINERS=$(docker ps -aq --filter "ancestor=$PREVIOUS_IMAGE") || exit 20
  if [ -n "$CONTAINERS" ]; then continue; fi
  DIGESTS=$(docker image inspect -f '{{range .RepoDigests}}{{println .}}{{end}}' "$PREVIOUS_IMAGE") || exit 20
  if [ -n "$DIGESTS" ]; then
    while IFS= read -r REFERENCE; do
      docker image rm --no-prune "$REFERENCE" > "$DIRECTORY/cleanup-output" 2>&1 || exit 20
    done <<DIGESTS
$DIGESTS
DIGESTS
  else
    docker image rm --no-prune "$PREVIOUS_IMAGE" > "$DIRECTORY/cleanup-output" 2>&1 || exit 20
  fi
  if image_removed; then
    rm "$CANDIDATE"
  else
    STATUS=$?
    if [ "$STATUS" != 10 ]; then exit 20; fi
  fi
done
`
}

const shellHomeAccountScript = `set -eu
ACCOUNT_UID=$(id -u)
ACCOUNT_GID=$(id -g)
test -d "$HOME"
cd "$HOME"
test "$(pwd -P)" = "$HOME"
printf "%s:%s:%s\n" "$ACCOUNT_UID" "$ACCOUNT_GID" "$HOME"`

const shellHomeScript = `SHELL_ACCOUNT=$(
  unset HOME
  docker run --rm --network none --read-only --env HOME --user "$SHELL_USER" --entrypoint sh "$IMAGE" -c '` + shellHomeAccountScript + `'
)
CARRIAGE_RETURN=$(printf '\r')
case "$SHELL_ACCOUNT" in *'
'*|*"$CARRIAGE_RETURN"*) exit 20 ;; esac
IFS=: read -r SHELL_UID SHELL_GID SHELL_HOME <<ACCOUNT
$SHELL_ACCOUNT
ACCOUNT
case "$SHELL_UID" in ''|*[!0-9]*) exit 20 ;; esac
case "$SHELL_GID" in ''|*[!0-9]*) exit 20 ;; esac
case "$SHELL_HOME" in
  /|/etc|/etc/gitlab-runner|/etc/gitlab-runner/*|*,*|*:*|'') exit 20 ;;
  /*) ;;
  *) exit 20 ;;
esac
IMAGE_VOLUMES=$(docker image inspect -f '{{range $path, $_ := .Config.Volumes}}{{println $path}}{{end}}' "$IMAGE")
while IFS= read -r IMAGE_VOLUME; do
  case "$IMAGE_VOLUME" in "$SHELL_HOME"/*) exit 20 ;; esac
done <<VOLUMES
$IMAGE_VOLUMES
VOLUMES
if [ -n "$CONTAINER" ]; then
  HOME_MOUNTS=$(docker inspect -f '{{range .Mounts}}{{if eq .Type "volume"}}{{printf "%s:%s:%t\n" .Name .Destination .RW}}{{end}}{{end}}' "$CONTAINER")
  case "
$HOME_MOUNTS
" in *"
$HOME_VOLUME:$SHELL_HOME:true
"*) ;; *) exit 20 ;; esac
fi
if ! docker volume inspect "$HOME_VOLUME" >/dev/null 2>&1; then
  VOLUMES=$(docker volume ls --quiet --filter "name=$HOME_VOLUME")
  case "
$VOLUMES
" in *"
$HOME_VOLUME
"*) exit 20 ;; esac
  test -z "$CONTAINER"
  docker volume create --driver local \
    --label "org.gitlab-runner-controller.owner=$OWNER" \
    --label "org.gitlab-runner-controller.purpose=shell-home" \
    --label "org.gitlab-runner-controller.shell-user=$SHELL_USER" \
    --label "org.gitlab-runner-controller.shell-home=$SHELL_HOME" \
    --label "org.gitlab-runner-controller.shell-uid=$SHELL_UID" \
    --label "org.gitlab-runner-controller.shell-gid=$SHELL_GID" "$HOME_VOLUME" >/dev/null
fi
HOME_METADATA=$(docker volume inspect -f '{{.Driver}}{{"\n"}}{{len .Options}}{{"\n"}}{{index .Labels "org.gitlab-runner-controller.owner"}}{{"\n"}}{{index .Labels "org.gitlab-runner-controller.purpose"}}{{"\n"}}{{index .Labels "org.gitlab-runner-controller.shell-user"}}{{"\n"}}{{index .Labels "org.gitlab-runner-controller.shell-home"}}{{"\n"}}{{index .Labels "org.gitlab-runner-controller.shell-uid"}}{{"\n"}}{{index .Labels "org.gitlab-runner-controller.shell-gid"}}' "$HOME_VOLUME")
test "$HOME_METADATA" = "$(printf 'local\n0\n%s\nshell-home\n%s\n%s\n%s\n%s' "$OWNER" "$SHELL_USER" "$SHELL_HOME" "$SHELL_UID" "$SHELL_GID")"
docker run --rm --network none --read-only --user "$SHELL_UID:$SHELL_GID" \
  --mount "type=volume,source=$HOME_VOLUME,target=$SHELL_HOME" \
  --entrypoint sh "$IMAGE" -c 'test -d "$1" && test -w "$1"' home "$SHELL_HOME"
`

func shellHomeVolume(owner, user string) string {
	digest := sha256.Sum256([]byte(owner + "\x00" + user))
	return fmt.Sprintf("grc-shell-home-%x", digest)
}

func launcher(spec provider.RunnerSpec, options RuntimeOptions, lifecycle provider.Lifecycle) string {
	homeScript, homeMount := "", ""
	if lifecycle == provider.Retained && options.Executor == "shell" {
		homeScript = "HOME_VOLUME=" + quote(shellHomeVolume(spec.Name, options.ShellUser)) + "\n" + shellHomeScript
		homeMount = "set -- \"$@\" --mount \"type=volume,source=$HOME_VOLUME,target=$SHELL_HOME\"\n"
	}
	return strings.NewReplacer("@IMAGE@", quote(options.Image), "@EXECUTOR@", quote(options.Executor), "@USER@", quote(options.ShellUser), "@OWNER@", quote(spec.Name), "@REVISION@", quote(spec.Revision), "@HOME_SCRIPT@", homeScript, "@HOME_MOUNT@", homeMount).Replace(`set -eu
IMAGE=@IMAGE@
EXECUTOR=@EXECUTOR@
SHELL_USER=@USER@
OWNER=@OWNER@
REVISION=@REVISION@
SHELL_HOME="/home/$SHELL_USER"
CONFIG=/opt/gitlab-runner-controller/config
chmod 700 "$CONFIG"
chmod 600 "$CONFIG/config.toml"
CONTAINER=$(docker ps -aq --filter 'name=^/gitlab-runner-controller$')
if [ -n "$CONTAINER" ]; then
  test "$(docker inspect -f '{{index .Config.Labels "org.gitlab-runner-controller.owner"}}' "$CONTAINER")" = "$OWNER"
  test "$(docker inspect -f '{{.State.Running}}' "$CONTAINER")" != true
fi
IMAGE=$(docker image inspect -f '{{.Id}}' "$IMAGE")
test -n "$IMAGE"
@HOME_SCRIPT@if [ -n "$CONTAINER" ]; then docker rm "$CONTAINER" >/dev/null; fi
set -- docker run -d --name gitlab-runner-controller --user 0:0 --restart no \
  --stop-signal SIGQUIT --stop-timeout 1800 \
  --label "org.gitlab-runner-controller.owner=$OWNER" \
  --label "org.gitlab-runner-controller.revision=$REVISION" -v "$CONFIG:/etc/gitlab-runner"
if [ "$EXECUTOR" = docker ]; then
  set -- "$@" -v /var/run/docker.sock:/var/run/docker.sock
fi
@HOME_MOUNT@set -- "$@" --entrypoint gitlab-runner "$IMAGE" run --config /etc/gitlab-runner/config.toml
if [ "$EXECUTOR" = shell ]; then
  set -- "$@" --user "$SHELL_USER" --working-directory "$SHELL_HOME"
fi
"$@" >/dev/null
test "$(docker inspect -f '{{.State.Running}}' gitlab-runner-controller)" = true
`)
}

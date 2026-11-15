package ixlabs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
)

func TestTaggedImageRefreshBeforeRunnerStart(t *testing.T) {
	for _, test := range []struct {
		name         string
		lifecycle    provider.Lifecycle
		pinned       bool
		registryCode int
		cacheCode    int
		cleanupCode  int
		preparations []int
		wantLaunch   bool
		wantError    bool
	}{
		{name: "unchanged", preparations: []int{0}, wantLaunch: true},
		{name: "changed", preparations: []int{10, 0}, wantLaunch: true},
		{name: "registry unavailable", registryCode: 503, wantLaunch: true, wantError: true},
		{name: "private image", registryCode: 401, wantLaunch: true, wantError: true},
		{name: "registry unavailable during pull", registryCode: 503, cacheCode: 10, wantError: true},
		{name: "pull failed", preparations: []int{10, 30}, wantLaunch: true, wantError: true},
		{name: "Docker failure", preparations: []int{20}, wantError: true},
		{name: "cleanup failed", preparations: []int{0}, cleanupCode: 20, wantLaunch: true, wantError: true},
		{name: "digest pin", pinned: true, wantLaunch: true},
		{name: "disposable", lifecycle: provider.Disposable, wantLaunch: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			const image = "registry.example.test/team/runner:lts"
			selected := image
			if test.pinned {
				selected += "@" + registryDigest
			}
			heads, preparations, writes, launches, cleanups := 0, 0, 0, 0, 0
			started := false
			p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
				switch request.Params.Name {
				case "write_file":
					writes++
					reply(t, w, request, map[string]any{"ok": true})
				case "run_shell_command":
					var command string
					if err := json.Unmarshal(request.Params.Arguments["cmd"], &command); err != nil {
						t.Fatal(err)
					}
					code := 0
					switch {
					case strings.Contains(command, "docker run -d"):
						launches++
						started = true
						if !test.wantError && !test.pinned && test.lifecycle != provider.Disposable {
							if heads == 0 || preparations == 0 {
								t.Error("runner launched before digest verification")
							}
						}
						if !strings.Contains(command, "IMAGE="+quote(selected)) {
							t.Error("launcher selected an unverified image")
						}
					case strings.Contains(command, "CONTAINER=$(docker ps"):
						if !started {
							code = 10
						}
					case strings.Contains(command, "docker image rm --no-prune"):
						cleanups++
						if !started || launches != 1 {
							t.Error("image cleanup preceded successful manager replacement")
						}
						code = test.cleanupCode
					case strings.Contains(command, "flock -n -E 10"):
						if test.registryCode != 0 {
							if !strings.Contains(command, "TARGET="+quote(selected)) {
								t.Error("registry failure did not check the cached image under its pull lock")
							}
							code = test.cacheCode
							break
						}
						if writes != 0 || launches != 0 || heads == 0 || !strings.Contains(command, "TARGET="+quote("registry.example.test/team/runner@"+registryDigest)) {
							t.Error("refresh did not precede configuration with the resolved digest")
						}
						if preparations >= len(test.preparations) {
							t.Error("unexpected image preparation")
							code = 20
						} else {
							code = test.preparations[preparations]
						}
						preparations++
					}
					if strings.Contains(command, runtimeSpec().Token) {
						t.Error("runner token in image refresh commands")
					}
					reply(t, w, request, map[string]any{"exitCode": code})
				default:
					t.Errorf("unexpected MCP tool %s", request.Params.Name)
				}
			})
			if test.lifecycle != "" {
				p.description.Lifecycle = test.lifecycle
			}
			registryFixture(t, p, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/" {
					return
				}
				heads++
				if r.URL.Path != "/v2/team/runner/manifests/lts" {
					t.Error("unexpected registry operation")
				}
				manifestHeaders(w)
				if test.registryCode != 0 {
					w.WriteHeader(test.registryCode)
				}
			})
			spec := runtimeSpec()
			spec.Options = json.RawMessage(`{"image":"` + selected + `"}`)
			if len(test.preparations) == 2 {
				ready, err := p.Configure(t.Context(), "retained", nil, spec)
				if ready || err != nil || writes != 0 || launches != 0 {
					t.Fatalf("pending refresh wrote configuration or launched: ready=%v err=%v", ready, err)
				}
			}
			ready, err := p.Configure(t.Context(), "retained", nil, spec)
			if ready != (test.wantLaunch && !test.wantError) || (err != nil) != test.wantError || (launches == 1 && writes == 1) != test.wantLaunch {
				t.Fatalf("ready=%v err=%v writes=%d launches=%d", ready, err, writes, launches)
			}
			if test.wantError {
				switch test.name {
				case "pull failed":
					requireResultDiagnostic(t, err, provider.Transient, "run_shell_command", "RunnerImageRefresh_Exit30")
				case "Docker failure":
					requireResultDiagnostic(t, err, provider.Transient, "run_shell_command", "RunnerImagePreparation_Exit20")
				case "cleanup failed":
					requireResultDiagnostic(t, err, provider.Transient, "run_shell_command", "RunnerImageCleanup_Exit20")
				case "registry unavailable", "registry unavailable during pull", "private image":
					var failure *provider.Error
					if !errors.As(err, &failure) || failure.Diagnostic == nil || failure.Diagnostic.Operation != "registry_head" || failure.Diagnostic.HTTPStatus != test.registryCode || failure.Diagnostic.Code != "RunnerImageRefreshFailed" {
						t.Fatalf("cached fallback lost registry diagnostic: %v", err)
					}
				}
			}
			if (test.pinned || test.lifecycle == provider.Disposable) && heads != 0 {
				t.Error("immutable or disposable runner contacted the registry")
			}
			wantCleanups := 0
			if test.wantLaunch && !test.pinned && test.lifecycle != provider.Disposable {
				wantCleanups = 1
			}
			if cleanups != wantCleanups {
				t.Fatalf("image cleanups=%d, want %d", cleanups, wantCleanups)
			}
			if test.wantLaunch {
				previousHeads := heads
				ready, err = p.Configure(t.Context(), "retained", nil, spec)
				if !ready || err != nil || launches != 1 || heads != previousHeads {
					t.Fatalf("running runner was not preserved: ready=%v err=%v launches=%d", ready, err, launches)
				}
			}
		})
	}
}

func TestRunningTaggedRunnerSkipsAllImageWork(t *testing.T) {
	for _, code := range []int{0, 20} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			commands := 0
			p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
				commands++
				if request.Params.Name != "run_shell_command" || commands != 1 {
					t.Error("running runner performed image work or a mutation")
				}
				reply(t, w, request, map[string]any{"exitCode": code})
			})
			registryFixture(t, p, func(http.ResponseWriter, *http.Request) { t.Error("running runner contacted registry") })
			spec := runtimeSpec()
			spec.Options = json.RawMessage(`{"image":"registry.example.test/runner:lts"}`)
			ready, err := p.Configure(t.Context(), "busy", nil, spec)
			if ready != (code == 0) || (err != nil) != (code != 0) || commands != 1 {
				t.Fatalf("running manager: ready=%v err=%v commands=%d", ready, err, commands)
			}
		})
	}
}

func TestRetainedResumePreparesChangedImageBeforeWritingOrLaunching(t *testing.T) {
	const image = "gitlab/gitlab-runner:replacement@sha256:123"
	inspections, preparations, writes, launches := 0, 0, 0, 0
	p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
		switch request.Params.Name {
		case "get_play_tasks":
			reply(t, w, request, map[string]any{"tasks": []any{map[string]any{"name": "init_pull_runner_image", "status": "completed"}}})
		case "write_file":
			writes++
			reply(t, w, request, map[string]any{"ok": true})
		case "run_shell_command":
			var command string
			if err := json.Unmarshal(request.Params.Arguments["cmd"], &command); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(command, runtimeSpec().Token) {
				t.Error("runner token in image preparation")
			}
			code := 0
			switch {
			case strings.Contains(command, "CONTAINER=$(docker ps") && !strings.Contains(command, "docker run -d"):
				code = 10
			case strings.HasSuffix(command, "image_available\n"):
				inspections++
				if !strings.Contains(command, "IMAGE="+quote(image)) {
					t.Error("inspection selected the original image")
				}
				if inspections == 1 {
					code = 10
				}
			case strings.Contains(command, "flock -n -E 10"):
				preparations++
				if !strings.Contains(command, "IMAGE="+quote(image)) {
					t.Error("preparation selected the original image")
				}
				if preparations == 1 {
					code = 10
				}
			case strings.Contains(command, "docker run -d"):
				launches++
				if !strings.Contains(command, "IMAGE="+quote(image)) {
					t.Error("launcher selected the original image")
				}
			}
			reply(t, w, request, map[string]any{"exitCode": code})
		default:
			t.Errorf("unexpected tool %s", request.Params.Name)
		}
	})
	spec := runtimeSpec()
	spec.Options = json.RawMessage(`{"image":"` + image + `"}`)
	spec.Revision = "changed-image"
	ready, err := p.Configure(context.Background(), "retained", nil, spec)
	if err != nil || ready || writes != 0 || launches != 0 {
		t.Fatalf("pending image: ready=%v err=%v writes=%d launches=%d", ready, err, writes, launches)
	}
	ready, err = p.Configure(context.Background(), "retained", nil, spec)
	if err != nil || !ready || inspections != 2 || preparations != 1 || writes != 1 || launches != 1 {
		t.Fatalf("prepared image: ready=%v err=%v preparations=%d writes=%d launches=%d", ready, err, preparations, writes, launches)
	}
}

func TestImagePullWorkerVerifiesImageAndRecoversFromFailure(t *testing.T) {
	dir := t.TempDir()
	tools := filepath.Join(dir, "tools")
	if err := os.Mkdir(tools, 0700); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"docker": `#!/bin/sh
set -eu
case "$1 $2" in
  'image inspect') test "$3" = runner:new; test -f "$FIXTURE/image" ;;
  'image ls') exit 0 ;;
  'pull runner:new')
    printf 'pull\n' >> "$FIXTURE/pulled"
    if [ -f "$FIXTURE/fail" ]; then exit 1; fi
    : > "$FIXTURE/image" ;;
  *) exit 1 ;;
esac
`,
		"timeout": "#!/bin/sh\nset -eu\ntest \"$1\" = 240\nshift\nexec \"$@\"\n",
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "fail"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	run := func() {
		t.Helper()
		command := exec.Command("sh", "-c", imagePullWorker, "pull", "runner:new", dir)
		command.Env = []string{"PATH=" + tools + ":/usr/bin:/bin", "FIXTURE=" + dir}
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("worker: %s %v", output, err)
		}
	}
	run()
	if _, err := os.Stat(filepath.Join(dir, "failed")); err != nil {
		t.Fatal("failed image pull did not create failure marker")
	}
	if _, err := os.Stat(filepath.Join(dir, "complete")); !os.IsNotExist(err) {
		t.Fatal("failed image pull marked complete")
	}
	if err := os.Remove(filepath.Join(dir, "fail")); err != nil {
		t.Fatal(err)
	}
	run()
	if _, err := os.Stat(filepath.Join(dir, "complete")); err != nil {
		t.Fatal("verified image did not create completion marker")
	}
	if _, err := os.Stat(filepath.Join(dir, "failed")); !os.IsNotExist(err) {
		t.Fatal("retry retained the failed marker")
	}
	run()
	pulls, err := os.ReadFile(filepath.Join(dir, "pulled"))
	if err != nil {
		t.Fatal(err)
	}
	if string(pulls) != "pull\npull\n" {
		t.Fatalf("available image was pulled again: %s", pulls)
	}
}

func TestRetainedResumeUsesSelectedImageWithoutCreationTask(t *testing.T) {
	for _, test := range []struct {
		name      string
		imageCode int
		wantTasks int
		wantReady bool
	}{
		{"image present", 0, 0, true},
		{"image absent", 10, 1, false},
		{"inspection failed", 20, 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			const image = "runner:replacement@sha256:123"
			tasks, writes, launches := 0, 0, 0
			p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
				switch request.Params.Name {
				case "get_play_tasks":
					tasks++
					reply(t, w, request, map[string]any{"tasks": []any{}})
				case "write_file":
					writes++
					reply(t, w, request, map[string]any{"ok": true})
				case "run_shell_command":
					var command string
					if err := json.Unmarshal(request.Params.Arguments["cmd"], &command); err != nil {
						t.Fatal(err)
					}
					if strings.Contains(command, runtimeSpec().Token) {
						t.Error("runner token in shell command")
					}
					code := 0
					switch {
					case strings.Contains(command, "docker run -d"):
						launches++
						if !strings.Contains(command, "IMAGE="+quote(image)) {
							t.Error("launcher did not select the replacement image")
						}
					case strings.Contains(command, "CONTAINER=$(docker ps"):
						code = 10
					case strings.HasSuffix(command, "image_available\n"):
						if !strings.Contains(command, "IMAGE="+quote(image)) {
							t.Error("inspection did not select the replacement image")
						}
						code = test.imageCode
					case strings.Contains(command, "flock -n -E 10"):
						t.Error("image pull started before creation task verification")
					}
					reply(t, w, request, map[string]any{"exitCode": code})
				default:
					t.Errorf("unexpected tool %s", request.Params.Name)
				}
			})
			spec := runtimeSpec()
			spec.Options = json.RawMessage(`{"image":"` + image + `"}`)
			ready, err := p.Configure(context.Background(), "retained", nil, spec)
			if ready != test.wantReady || (err == nil) != test.wantReady || tasks != test.wantTasks || (writes == 1 && launches == 1) != test.wantReady {
				t.Fatalf("ready=%v err=%v tasks=%d writes=%d launches=%d", ready, err, tasks, writes, launches)
			}
		})
	}
}

func TestImageInspectionDistinguishesAbsenceFromFailure(t *testing.T) {
	for _, test := range []struct {
		name, inspect, list string
		want                int
	}{
		{"present", "exit 0", "exit 99", 0},
		{"absent", "exit 1", "exit 0", 10},
		{"daemon failure", "exit 1", "exit 1", 20},
		{"listed but uninspectable", "exit 1", "echo sha256:123", 20},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			script := "#!/bin/sh\nset -eu\ncase \"$1 $2\" in\n'image inspect') test \"$3\" = runner:replacement; " + test.inspect + ";;\n'image ls') " + test.list + ";;\n*) exit 99;;\nesac\n"
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			command := exec.Command("sh", "-c", imageAvailabilityCommand("runner:replacement"))
			command.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
			if err := command.Run(); err != nil {
				if failure, ok := err.(*exec.ExitError); !ok || failure.ExitCode() != test.want {
					t.Fatalf("inspection: %v, want exit %d", err, test.want)
				}
			} else if test.want != 0 {
				t.Fatalf("inspection passed, want exit %d", test.want)
			}
		})
	}
}

func TestImagePreparationFailureNeverLaunchesOldManager(t *testing.T) {
	p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
		switch request.Params.Name {
		case "get_play_tasks":
			reply(t, w, request, map[string]any{"tasks": []any{map[string]any{"name": "init_pull_runner_image", "status": "completed"}}})
		case "run_shell_command":
			var command string
			if err := json.Unmarshal(request.Params.Arguments["cmd"], &command); err != nil {
				t.Fatal(err)
			}
			code := 10
			if strings.Contains(command, "flock -n -E 10") {
				code = 20
			}
			reply(t, w, request, map[string]any{"exitCode": code})
		default:
			t.Errorf("mutation after failed image preparation: %s", request.Params.Name)
		}
	})
	if ready, err := p.Configure(context.Background(), "retained", nil, runtimeSpec()); ready || err == nil {
		t.Fatalf("image failure: %v %v", ready, err)
	}
}

const refreshDockerFixture = `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$FIXTURE/calls"
case "$1 $2" in
  'image inspect')
    if [ -f "$FIXTURE/daemon-failure" ]; then exit 1; fi
    if [ "$3" = -f ]; then
      if [ -f "$FIXTURE/metadata-failure" ]; then exit 1; fi
      case "$4" in
        '{{.Id}}') cat "$FIXTURE/image-id" ;;
        *RepoDigests*)
          if [ "$5" = runner:lts ]; then
            printf 'registry.example.test/team/runner@%s\n' "$(cat "$FIXTURE/image")"
          elif [ ! -f "$FIXTURE/digests-cleared" ]; then
            printf 'registry.example.test/team/runner@%s\n' "$5"
            if [ -f "$FIXTURE/multiple-digests" ]; then printf 'mirror.example.test/team/runner@%s\n' "$5"; fi
          fi ;;
        *RepoTags*)
          test ! -f "$FIXTURE/old-metadata-failure"
          test -f "$FIXTURE/images/$5"
          if [ -f "$FIXTURE/tags" ]; then cat "$FIXTURE/tags"; fi ;;
        *) exit 99 ;;
      esac
    else
      case "$3" in
        sha256:*) test -f "$FIXTURE/images/$3" ;;
        *) test -f "$FIXTURE/image" ;;
      esac
    fi ;;
  'image ls')
    test ! -f "$FIXTURE/daemon-failure"
    if [ "$*" = 'image ls --all --quiet --no-trunc' ]; then
      for IMAGE_FILE in "$FIXTURE/images/"*; do
        if [ -f "$IMAGE_FILE" ]; then printf '%s\n' "${IMAGE_FILE##*/}"; fi
      done
    fi ;;
  'ps -aq')
    test "$3" = --filter
    test "$4" = "ancestor=${4#ancestor=}"
    test ! -f "$FIXTURE/query-failure"
    if [ -f "$FIXTURE/in-use" ]; then printf 'container\n'; fi ;;
  'image rm')
    test "$3" = --no-prune
    test "$#" = 4
    test ! -f "$FIXTURE/remove-failure"
    test ! -f "$FIXTURE/raced-container"
    case "$4" in
      *@*)
        REMOVED_ID=${4##*@}
        if [ -f "$FIXTURE/untag-only" ]; then : > "$FIXTURE/digests-cleared"; exit 0; fi
        if [ -f "$FIXTURE/multiple-digests" ] && [ ! -f "$FIXTURE/digest-removed" ]; then
          : > "$FIXTURE/digest-removed"
          exit 0
        fi ;;
      *)
        test ! -f "$FIXTURE/multiple-digests"
        REMOVED_ID=$4 ;;
    esac
    rm "$FIXTURE/images/$REMOVED_ID"
    printf '%s\n' "$REMOVED_ID" >> "$FIXTURE/removed-images" ;;
  pull\ *)
    test "$2" = "$EXPECTED_TARGET"
    printf '%s\n' "$2" >> "$FIXTURE/pulled"
    if [ -f "$FIXTURE/pull-failure" ]; then exit 1; fi
    printf '%s' "${2##*@}" > "$FIXTURE/downloaded"
    : > "$FIXTURE/images/${2##*@}" ;;
  tag\ *)
    test "$2" = "$EXPECTED_TARGET"
    test "$3" = runner:lts
    if [ -f "$FIXTURE/tag-failure" ]; then exit 1; fi
    cp "$FIXTURE/downloaded" "$FIXTURE/image"
    cp "$FIXTURE/downloaded" "$FIXTURE/image-id"
    printf '%s\n' "$3" >> "$FIXTURE/tagged" ;;
  *) exit 99 ;;
esac
`

func refreshFixture(t *testing.T, image, fault string) string {
	t.Helper()
	directory := t.TempDir()
	tools := filepath.Join(directory, "tools")
	if err := os.Mkdir(tools, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(directory, "images"), 0700); err != nil {
		t.Fatal(err)
	}
	previousID := "sha256:" + strings.Repeat("c", 64)
	if err := os.WriteFile(filepath.Join(directory, "images", previousID), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "image-id"), []byte(previousID), 0600); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"docker":  refreshDockerFixture,
		"timeout": "#!/bin/sh\nset -eu\ntest \"$1\" = 240\nshift\nexec \"$@\"\n",
		"flock":   "#!/bin/sh\nset -eu\ntest \"$*\" = '-n -E 10 9'\nif [ -f \"$FIXTURE/busy\" ]; then exit 10; fi\nif [ -f \"$FIXTURE/lock-failure\" ]; then exit 20; fi\n",
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "image"), []byte(image), 0600); err != nil {
		t.Fatal(err)
	}
	if fault != "" {
		if err := os.WriteFile(filepath.Join(directory, fault), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return directory
}

func runRefreshScript(t *testing.T, directory, script string, arguments ...string) int {
	t.Helper()
	command := exec.Command("sh", append([]string{"-c", script, "pull"}, arguments...)...)
	expectedTarget := "registry.example.test/team/runner@" + registryDigest
	if len(arguments) > 2 {
		expectedTarget = arguments[2]
	}
	command.Env = []string{"PATH=" + filepath.Join(directory, "tools") + ":/usr/bin:/bin", "FIXTURE=" + directory, "EXPECTED_TARGET=" + expectedTarget}
	output, err := command.CombinedOutput()
	if err != nil {
		if failure, ok := err.(*exec.ExitError); ok {
			return failure.ExitCode()
		}
		t.Fatalf("refresh shell failed: %v %s", err, output)
	}
	return 0
}

func TestRefreshWorkerPullsOnlyChangedDigestsAndKeepsTheTag(t *testing.T) {
	for _, test := range []struct {
		name, image, fault string
		wantPull, failed   bool
	}{
		{"unchanged index digest", registryDigest, "", false, false},
		{"changed index digest", "sha256:old", "", true, false},
		{"no recorded digest", "", "", true, false},
		{"registry pull failure", "sha256:old", "pull-failure", true, true},
		{"tag failure", "sha256:old", "tag-failure", true, true},
		{"daemon failure", "sha256:old", "daemon-failure", false, true},
		{"metadata failure", "sha256:old", "metadata-failure", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := refreshFixture(t, test.image, test.fault)
			target := "registry.example.test/team/runner@" + registryDigest
			if code := runRefreshScript(t, directory, imagePullWorker, "runner:lts", directory, target); code != 0 {
				t.Fatalf("worker exit %d", code)
			}
			_, err := os.Stat(filepath.Join(directory, "pulled"))
			if (err == nil) != test.wantPull {
				t.Fatal("worker pulled an unchanged digest or skipped a changed digest")
			}
			_, err = os.Stat(filepath.Join(directory, "failed"))
			if (err == nil) != test.failed {
				t.Fatal("worker failure marker is incorrect")
			}
			_, err = os.Stat(filepath.Join(directory, "complete"))
			if (err == nil) == test.failed {
				t.Fatal("worker completion marker is incorrect")
			}
			local, err := os.ReadFile(filepath.Join(directory, "image"))
			if err != nil || (!test.failed && string(local) != registryDigest) || (test.failed && string(local) != test.image) {
				t.Fatal("worker lost the cached image or failed to update the configured tag")
			}
			if test.wantPull && !test.failed {
				if code := runRefreshScript(t, directory, imagePullWorker, "runner:lts", directory, target); code != 0 {
					t.Fatalf("unchanged worker exit %d", code)
				}
				pulls, err := os.ReadFile(filepath.Join(directory, "pulled"))
				if err != nil || string(pulls) != target+"\n" {
					t.Fatal("updated tag caused another image pull")
				}
			}
		})
	}
}

func TestRefreshPreparationPreservesCacheAcrossPendingAndFailedPulls(t *testing.T) {
	for _, test := range []struct {
		name, fault string
		failed      bool
		want        int
	}{
		{"pull in progress", "busy", false, 10},
		{"failed pull", "", true, 30},
		{"failed pull still locked", "busy", true, 10},
		{"lock failure", "lock-failure", false, 20},
		{"daemon failure", "daemon-failure", false, 20},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := refreshFixture(t, "sha256:cached", test.fault)
			script := strings.ReplaceAll(imagePreparationCommand("runner:lts", "registry.example.test/team/runner@"+registryDigest), "/opt/gitlab-runner-controller/image-pulls", directory)
			if test.failed {
				_, path, ok := strings.Cut(script, "DIRECTORY='")
				if !ok {
					t.Fatal("image preparation omitted its private directory")
				}
				path, _, _ = strings.Cut(path, "'\n")
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "failed"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if code := runRefreshScript(t, directory, script); code != test.want {
				t.Fatalf("preparation exit %d, want %d", code, test.want)
			}
			image, err := os.ReadFile(filepath.Join(directory, "image"))
			if err != nil || string(image) != "sha256:cached" {
				t.Fatal("pending or failed preparation changed the cached image")
			}
			if _, err := os.Stat(filepath.Join(directory, "pulled")); !os.IsNotExist(err) {
				t.Fatal("pending or failed preparation started a concurrent worker")
			}
		})
	}
}

func TestReplacedImageCleanupPreservesImagesInUseAndRetriesFailures(t *testing.T) {
	for _, test := range []struct {
		name, fault, tags string
		workerFailed      bool
		missing           bool
		wantRemoved       bool
		want              int
	}{
		{name: "unused old image", wantRemoved: true},
		{name: "multiple repository digests", fault: "multiple-digests", wantRemoved: true},
		{name: "local image without repository digests", fault: "digests-cleared", wantRemoved: true},
		{name: "untagging leaves the image present", fault: "untag-only"},
		{name: "running container", fault: "in-use"},
		{name: "stopped container", fault: "in-use"},
		{name: "another image tag", tags: "runner:keep\n"},
		{name: "cached fallback", workerFailed: true},
		{name: "already removed", missing: true},
		{name: "Docker unavailable", fault: "daemon-failure", want: 20},
		{name: "old image uninspectable", fault: "old-metadata-failure", want: 20},
		{name: "container query failed", fault: "query-failure", want: 20},
		{name: "removal failed", fault: "remove-failure", want: 20},
		{name: "container created during cleanup", fault: "raced-container", want: 20},
		{name: "pull holds lock", fault: "busy", want: 10},
	} {
		t.Run(test.name, func(t *testing.T) {
			workerFault := ""
			if test.workerFailed {
				workerFault = "pull-failure"
			}
			directory := refreshFixture(t, "sha256:old", workerFault)
			previousID := "sha256:" + strings.Repeat("c", 64)
			unrelatedID := "sha256:" + strings.Repeat("e", 64)
			if err := os.WriteFile(filepath.Join(directory, "images", unrelatedID), nil, 0600); err != nil {
				t.Fatal(err)
			}
			target := "registry.example.test/team/runner@" + registryDigest
			if code := runRefreshScript(t, directory, imagePullWorker, "runner:lts", directory, target); code != 0 {
				t.Fatalf("worker exit %d", code)
			}
			candidate := filepath.Join(directory, "obsolete-images", previousID)
			if _, err := os.Stat(candidate); err != nil {
				t.Fatal("refresh did not retain the previous image ID for cleanup")
			}
			if test.fault != "" {
				if err := os.WriteFile(filepath.Join(directory, test.fault), []byte(test.name), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if test.tags != "" {
				if err := os.WriteFile(filepath.Join(directory, "tags"), []byte(test.tags), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if test.missing {
				if err := os.Remove(filepath.Join(directory, "images", previousID)); err != nil {
					t.Fatal(err)
				}
			}
			script := strings.ReplaceAll(imageCleanupCommand("runner:lts"), imagePullDirectory("runner:lts"), directory)
			if code := runRefreshScript(t, directory, script); code != test.want {
				t.Fatalf("cleanup exit %d, want %d", code, test.want)
			}
			removed, err := os.ReadFile(filepath.Join(directory, "removed-images"))
			if test.wantRemoved {
				if err != nil || string(removed) != previousID+"\n" {
					t.Fatal("cleanup did not remove the replaced image")
				}
			} else if !os.IsNotExist(err) {
				t.Fatal("cleanup removed an image that must be preserved")
			}
			_, err = os.Stat(candidate)
			if os.IsNotExist(err) != (test.wantRemoved || test.missing) {
				t.Fatal("cleanup lost a pending image ID or retained a completed deletion")
			}
			current, err := os.ReadFile(filepath.Join(directory, "image-id"))
			if err != nil {
				t.Fatal(err)
			}
			for _, preserved := range []string{string(current), unrelatedID} {
				if _, err := os.Stat(filepath.Join(directory, "images", preserved)); err != nil {
					t.Fatal("cleanup removed the current image or an unrelated image")
				}
			}
			if test.fault != "" {
				if err := os.Remove(filepath.Join(directory, test.fault)); err != nil {
					t.Fatal(err)
				}
				if code := runRefreshScript(t, directory, script); code != 0 {
					t.Fatalf("cleanup retry exit %d", code)
				}
				if _, err := os.Stat(filepath.Join(directory, "images", previousID)); !os.IsNotExist(err) {
					t.Fatal("cleanup retry kept an unused replaced image")
				}
			}
		})
	}
}

func TestCleanupRemembersOlderImagesAcrossMultipleTagUpdates(t *testing.T) {
	directory := refreshFixture(t, "sha256:old", "in-use")
	firstID := "sha256:" + strings.Repeat("c", 64)
	lastID := "sha256:" + strings.Repeat("d", 64)
	script := strings.ReplaceAll(imageCleanupCommand("runner:lts"), imagePullDirectory("runner:lts"), directory)
	for _, target := range []string{registryDigest, lastID} {
		if code := runRefreshScript(t, directory, imagePullWorker, "runner:lts", directory, "registry.example.test/team/runner@"+target); code != 0 {
			t.Fatalf("worker exit %d", code)
		}
		if code := runRefreshScript(t, directory, script); code != 0 {
			t.Fatalf("in-use cleanup exit %d", code)
		}
	}
	if err := os.Remove(filepath.Join(directory, "in-use")); err != nil {
		t.Fatal(err)
	}
	if code := runRefreshScript(t, directory, script); code != 0 {
		t.Fatalf("deferred cleanup exit %d", code)
	}
	removed, err := os.ReadFile(filepath.Join(directory, "removed-images"))
	if err != nil || len(strings.Fields(string(removed))) != 2 || !strings.Contains(string(removed), firstID) || !strings.Contains(string(removed), registryDigest) {
		t.Fatal("cleanup lost an older replaced image across tag updates")
	}
	if _, err := os.Stat(filepath.Join(directory, "images", lastID)); err != nil {
		t.Fatal("cleanup removed the newest image")
	}
}

func TestImageCleanupRejectsInvalidRecordedIDs(t *testing.T) {
	directory := refreshFixture(t, registryDigest, "")
	candidates := filepath.Join(directory, "obsolete-images")
	if err := os.Mkdir(candidates, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(candidates, "invalid-image-id"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(imageCleanupCommand("runner:lts"), imagePullDirectory("runner:lts"), directory)
	if code := runRefreshScript(t, directory, script); code != 20 {
		t.Fatalf("invalid cleanup record exit %d, want 20", code)
	}
	if _, err := os.Stat(filepath.Join(directory, "removed-images")); !os.IsNotExist(err) {
		t.Fatal("invalid cleanup record caused image removal")
	}
}

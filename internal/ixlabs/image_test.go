package ixlabs

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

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

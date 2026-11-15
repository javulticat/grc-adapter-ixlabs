package ixlabs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
)

const homeDockerFixture = `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$FIXTURE/calls"
COMMAND=$1
shift
case "$COMMAND" in
  ps)
    test ! -f "$FIXTURE/query-failed"
    if [ -f "$FIXTURE/container" ]; then printf 'manager\n'; fi ;;
  inspect)
    test "$3" = manager || test "$3" = gitlab-runner-controller
    test -f "$FIXTURE/container"
    case "$2" in
      *org.gitlab-runner-controller.owner*) cat "$FIXTURE/owner" ;;
      *State.Running*) cat "$FIXTURE/running" ;;
      *Mounts*) cat "$FIXTURE/mounts" ;;
      *) exit 99 ;;
    esac ;;
  image)
    test "$1" = inspect
    test ! -f "$FIXTURE/image-failed"
    for ARGUMENT in "$@"; do
      if [ -f "$FIXTURE/missing-image-reference" ] && [ "$ARGUMENT" = "$(cat "$FIXTURE/missing-image-reference")" ]; then exit 1; fi
    done
    if [ "$2" = -f ]; then
      case "$3" in
        '{{.Id}}') cat "$FIXTURE/image-id" ;;
        *RepoDigests*) cat "$FIXTURE/image-digests" ;;
        *Config.Volumes*) if [ -f "$FIXTURE/image-volumes" ]; then cat "$FIXTURE/image-volumes"; fi ;;
        *) exit 99 ;;
      esac
    fi ;;
  volume)
    SUBCOMMAND=$1
    shift
    case "$SUBCOMMAND" in
      inspect)
        test ! -f "$FIXTURE/volume-inspect-failed"
        test -f "$FIXTURE/volume"
        if [ "$1" = -f ]; then cat "$FIXTURE/volume"; fi ;;
      ls)
        test ! -f "$FIXTURE/volume-list-failed"
        if [ -f "$FIXTURE/volume" ]; then printf '%s\n' "$HOME_VOLUME"; fi ;;
      create)
        test ! -f "$FIXTURE/volume-create-failed"
        while [ "$#" -gt 1 ]; do
          case "$1" in
            --driver) test "$2" = local ;;
            --label)
              case "$2" in
                org.gitlab-runner-controller.owner=*) OWNER=${2#*=} ;;
                org.gitlab-runner-controller.purpose=*) PURPOSE=${2#*=} ;;
                org.gitlab-runner-controller.shell-user=*) SHELL_USER=${2#*=} ;;
                org.gitlab-runner-controller.shell-home=*) SHELL_HOME=${2#*=} ;;
                org.gitlab-runner-controller.shell-uid=*) SHELL_UID=${2#*=} ;;
                org.gitlab-runner-controller.shell-gid=*) SHELL_GID=${2#*=} ;;
                *) exit 99 ;;
              esac ;;
            *) exit 99 ;;
          esac
          shift 2
        done
        test "$1" = "$HOME_VOLUME"
        printf 'local\n0\n%s\n%s\n%s\n%s\n%s\n%s' "$OWNER" "$PURPOSE" "$SHELL_USER" "$SHELL_HOME" "$SHELL_UID" "$SHELL_GID" > "$FIXTURE/volume"
        printf 'created\n' >> "$FIXTURE/created" ;;
      *) exit 99 ;;
    esac ;;
  rm)
    test "$1" = manager
    rm "$FIXTURE/container"
    printf 'removed\n' >> "$FIXTURE/removed" ;;
  run)
    if [ "$1" = -d ]; then
      test ! -f "$FIXTURE/launch-failed"
      printf '%s\n' "$@" > "$FIXTURE/launch-args"
      : > "$FIXTURE/container"
      printf 'true\n' > "$FIXTURE/running"
      printf '%s:%s:true\n' "$HOME_VOLUME" "$SHELL_HOME" > "$FIXTURE/mounts"
      printf 'launched\n' >> "$FIXTURE/launched"
    else
      case "$*" in
        *'ACCOUNT_UID=$(id -u)'*)
          test -z "${HOME+x}"
          test "$#" = 13
          test "$1" = --rm
          test "$2" = --network && test "$3" = none
          test "$4" = --read-only
          test "$5" = --env && test "$6" = HOME
          test "$7" = --user && test "$8" = "$EXPECTED_SHELL_USER"
          test "$9" = --entrypoint && test "${10}" = sh
          test "${11}" = "$EXPECTED_IMAGE" && test "${12}" = -c
          test ! -f "$FIXTURE/account-failed"
          cat "$FIXTURE/account" ;;
        *'test -d "$1" && test -w "$1"'*)
          case "$*" in *volume-nocopy*) exit 99 ;; esac
          if [ ! -s "$FIXTURE/data" ]; then
            printf 'image seed\n' > "$FIXTURE/data"
            printf 'populated\n' >> "$FIXTURE/populated"
          fi
          test ! -f "$FIXTURE/home-unwritable"
          printf '%s\n' "$@" > "$FIXTURE/probe-args" ;;
        *) exit 99 ;;
      esac
    fi ;;
  *) exit 99 ;;
esac
`

type shellHomeFixture struct {
	directory string
	options   RuntimeOptions
	spec      provider.RunnerSpec
	home      string
}

func newShellHomeFixture(t *testing.T) *shellHomeFixture {
	t.Helper()
	f := &shellHomeFixture{directory: t.TempDir(), spec: runtimeSpec(), home: "/srv/build agent"}
	f.options, _ = runtimeOptions(f.spec.Options)
	f.options.Executor = "shell"
	f.write(t, "docker", homeDockerFixture)
	if err := os.Chmod(filepath.Join(f.directory, "docker"), 0700); err != nil {
		t.Fatal(err)
	}
	f.write(t, "owner", f.spec.Name)
	f.write(t, "running", "false")
	f.write(t, "mounts", "")
	f.write(t, "account", "1001:1002:"+f.home)
	f.write(t, "image-id", "sha256:"+strings.Repeat("a", 64))
	if err := os.Mkdir(filepath.Join(f.directory, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	f.write(t, "config/config.toml", "")
	return f
}

func (f *shellHomeFixture) write(t *testing.T, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.directory, name), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func (f *shellHomeFixture) read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.directory, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (f *shellHomeFixture) metadata() string {
	return fmt.Sprintf("local\n0\n%s\nshell-home\n%s\n%s\n1001\n1002", f.spec.Name, f.options.ShellUser, f.home)
}

func (f *shellHomeFixture) existing(t *testing.T) {
	t.Helper()
	f.write(t, "container", "")
	f.write(t, "volume", f.metadata())
	f.write(t, "mounts", shellHomeVolume(f.spec.Name, f.options.ShellUser)+":"+f.home+":true")
	f.write(t, "data", "retained cache\n")
}

func (f *shellHomeFixture) run(t *testing.T, lifecycle provider.Lifecycle) error {
	t.Helper()
	script := strings.ReplaceAll(launcher(f.spec, f.options, lifecycle), "/opt/gitlab-runner-controller/config", filepath.Join(f.directory, "config"))
	command := exec.Command("sh", "-c", script)
	command.Env = append(os.Environ(), "PATH="+f.directory+":/usr/bin:/bin", "FIXTURE="+f.directory, "HOME_VOLUME="+shellHomeVolume(f.spec.Name, f.options.ShellUser), "SHELL_HOME="+f.home, "EXPECTED_SHELL_USER="+f.options.ShellUser, "EXPECTED_IMAGE="+f.read(t, "image-id"))
	output, err := command.CombinedOutput()
	if len(output) != 0 {
		t.Logf("launcher output: %s", output)
	}
	return err
}

func TestMatchingDigestFromAnotherRepositoryLaunchesTheLocalImageID(t *testing.T) {
	f := newShellHomeFixture(t)
	f.options.Image = "registry.example.test/team/runner:lts"
	target := "registry.example.test/team/runner@" + registryDigest
	f.write(t, "image-digests", "mirror.example.test/preloaded/runner@"+registryDigest)
	f.write(t, "missing-image-reference", target)
	script := "set -eu\nIMAGE=" + quote(f.options.Image) + "\nTARGET=" + quote(target) + "\n" + imageAvailabilityScript + "image_prepared\n"
	command := exec.Command("sh", "-c", script)
	command.Env = []string{"PATH=" + f.directory + ":/usr/bin:/bin", "FIXTURE=" + f.directory}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("matching digest was not ready: %v %s", err, output)
	}
	if err := f.run(t, provider.Retained); err != nil {
		t.Fatalf("preloaded image launch: %v", err)
	}
	arguments := f.read(t, "launch-args")
	if !strings.Contains(arguments, "\n"+f.read(t, "image-id")+"\n") || strings.Contains(arguments, target) || strings.Contains(f.read(t, "calls"), "pull ") {
		t.Fatal("matching digest was pulled again or launched through an unavailable repository reference")
	}
}

func TestRetainedShellHomeSurvivesManagerRecreationAndResume(t *testing.T) {
	f := newShellHomeFixture(t)
	if err := f.run(t, provider.Retained); err != nil {
		t.Fatalf("initial launch: %v", err)
	}
	volume := shellHomeVolume(f.spec.Name, f.options.ShellUser)
	if f.read(t, "volume") != f.metadata() || f.read(t, "data") != "image seed\n" {
		t.Fatal("initial volume did not preserve image home metadata and contents")
	}
	if !strings.Contains(f.read(t, "probe-args"), "type=volume,source="+volume+",target="+f.home) || f.read(t, "populated") != "populated\n" {
		t.Fatal("new home did not use the image home mount for Docker population")
	}
	f.write(t, "data", "retained cache\n")
	for _, remove := range []bool{false, true} {
		f.write(t, "running", "false")
		if remove {
			if err := os.Remove(filepath.Join(f.directory, "container")); err != nil {
				t.Fatal(err)
			}
		}
		f.spec.Revision += "-changed"
		f.options.Image += "-changed"
		if err := f.run(t, provider.Retained); err != nil {
			t.Fatalf("recreation after manager removal=%v: %v", remove, err)
		}
		arguments := f.read(t, "launch-args")
		for _, want := range []string{"type=volume,source=" + volume + ",target=" + f.home + "\n", "--working-directory\n" + f.home, "--user\n" + f.options.ShellUser, "org.gitlab-runner-controller.revision=" + f.spec.Revision} {
			if !strings.Contains(arguments, want) {
				t.Fatalf("manager launch omitted %q: %s", want, arguments)
			}
		}
		if f.read(t, "data") != "retained cache\n" {
			t.Fatal("existing home was replaced or reinitialized")
		}
	}
	if f.read(t, "created") != "created\n" || f.read(t, "removed") != "removed\n" || f.read(t, "populated") != "populated\n" {
		t.Fatal("recreation changed the volume or removed an absent manager")
	}
}

func TestShellHomeAccountUsesDockerResolvedIdentity(t *testing.T) {
	for _, shell := range []string{"sh", "bash"} {
		for _, test := range []struct {
			name, home, idFailure string
			wantError             bool
		}{
			{"canonical home", "home", "", false},
			{"spaces in home", "home with spaces", "", false},
			{"unset home", "unset", "", true},
			{"empty home", "", "", true},
			{"missing directory", "missing", "", true},
			{"symlink home", "linked", "", true},
			{"relative home", "relative", "", true},
			{"noncanonical home", "home/.", "", true},
			{"UID failure", "home", "uid", true},
			{"GID failure", "home", "gid", true},
		} {
			t.Run(shell+"/"+test.name, func(t *testing.T) {
				directory, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				home := filepath.Join(directory, "home")
				if err := os.Mkdir(home, 0700); err != nil {
					t.Fatal(err)
				}
				switch test.home {
				case "", "relative":
					home = test.home
				case "home/.":
					home += "/."
				default:
					home = filepath.Join(directory, test.home)
				}
				if test.home == "linked" {
					if err := os.Symlink(directory, home); err != nil {
						t.Fatal(err)
					}
				} else if test.home == "home with spaces" || test.home == "relative" {
					if err := os.Mkdir(filepath.Join(directory, test.home), 0700); err != nil {
						t.Fatal(err)
					}
				}
				id := `#!/bin/sh
set -eu
case "$1" in
  -u) test "$ID_FAILURE" != uid; printf '1001\n' ;;
  -g) test "$ID_FAILURE" != gid; printf '1002\n' ;;
  *) exit 99 ;;
esac
`
				if err := os.WriteFile(filepath.Join(directory, "id"), []byte(id), 0700); err != nil {
					t.Fatal(err)
				}
				command := exec.Command(shell, "-c", shellHomeAccountScript)
				command.Dir = directory
				command.Env = []string{"PATH=" + directory + ":/usr/bin:/bin", "ID_FAILURE=" + test.idFailure}
				if test.home != "unset" {
					command.Env = append(command.Env, "HOME="+home)
				}
				output, err := command.CombinedOutput()
				if (err != nil) != test.wantError || (!test.wantError && string(output) != "1001:1002:"+home+"\n") {
					t.Fatalf("account lookup: output=%q error=%v", output, err)
				}
			})
		}
	}
}

func TestRetainedShellHomeLetsDockerPopulateAnEmptyExistingHome(t *testing.T) {
	f := newShellHomeFixture(t)
	f.existing(t)
	f.write(t, "data", "")
	if err := f.run(t, provider.Retained); err != nil {
		t.Fatal(err)
	}
	if f.read(t, "data") != "image seed\n" || f.read(t, "populated") != "populated\n" {
		t.Fatal("empty existing home did not use Docker's default image population")
	}
}

func TestRetainedShellHomePreservesVolumeAfterFailedLaunch(t *testing.T) {
	for _, test := range []struct {
		name, failure string
	}{
		{"volume creation", "volume-create-failed"},
		{"home permission probe", "home-unwritable"},
		{"manager launch", "launch-failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newShellHomeFixture(t)
			f.write(t, test.failure, "")
			if err := f.run(t, provider.Retained); err == nil {
				t.Fatal("failed launch was accepted")
			}
			if _, err := os.Stat(filepath.Join(f.directory, "launched")); !os.IsNotExist(err) {
				t.Fatalf("failed launch started a manager: %v", err)
			}
			if test.failure != "volume-create-failed" && f.read(t, "volume") != f.metadata() {
				t.Fatal("failed launch discarded the home volume")
			}
			if err := os.Remove(filepath.Join(f.directory, test.failure)); err != nil {
				t.Fatal(err)
			}
			if err := f.run(t, provider.Retained); err != nil {
				t.Fatalf("launch retry: %v", err)
			}
			if f.read(t, "data") != "image seed\n" || f.read(t, "created") != "created\n" || f.read(t, "populated") != "populated\n" {
				t.Fatal("retry replaced or repopulated the home volume")
			}
		})
	}
}

func TestRetainedShellHomePreservesDataAfterFailedManagerReplacement(t *testing.T) {
	f := newShellHomeFixture(t)
	f.existing(t)
	f.write(t, "launch-failed", "")
	if err := f.run(t, provider.Retained); err == nil {
		t.Fatal("failed manager replacement was accepted")
	}
	if f.read(t, "volume") != f.metadata() || f.read(t, "data") != "retained cache\n" {
		t.Fatal("failed manager replacement changed the home volume")
	}
	if err := os.Remove(filepath.Join(f.directory, "launch-failed")); err != nil {
		t.Fatal(err)
	}
	if err := f.run(t, provider.Retained); err != nil {
		t.Fatalf("manager replacement retry: %v", err)
	}
	if f.read(t, "data") != "retained cache\n" {
		t.Fatal("manager replacement retry changed retained data")
	}
}

func TestConfigureRejectsLauncherFailure(t *testing.T) {
	launches := 0
	p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
		switch request.Params.Name {
		case "write_file":
			reply(t, w, request, map[string]any{"ok": true})
		case "run_shell_command":
			var command string
			if err := json.Unmarshal(request.Params.Arguments["cmd"], &command); err != nil {
				t.Fatal(err)
			}
			code := 0
			if strings.Contains(command, "CONTAINER=$(docker ps") {
				code = 10
			}
			if strings.Contains(command, "docker run -d") {
				launches++
			}
			reply(t, w, request, map[string]any{"exitCode": code})
		default:
			t.Fatalf("unexpected configuration tool %s", request.Params.Name)
		}
	})
	spec := runtimeSpec()
	spec.Options = json.RawMessage(`{"executor":"shell"}`)
	ready, err := p.Configure(context.Background(), "retained", nil, spec)
	if ready || err == nil || launches != 1 {
		t.Fatalf("failed launcher: ready=%v error=%v launches=%d", ready, err, launches)
	}
}

func TestRetainedShellHomeRejectsUnsafeManagerBeforeRemoval(t *testing.T) {
	for _, test := range []struct{ name, file, value string }{
		{"foreign manager", "owner", "another-owner"},
		{"running manager", "running", "true"},
		{"legacy manager", "mounts", ""},
		{"foreign volume", "mounts", "other:/srv/build agent:true"},
		{"wrong mount destination", "mounts", "@VOLUME@:/home/gitlab-runner:true"},
		{"read-only mount", "mounts", "@VOLUME@:/srv/build agent:false"},
		{"image lookup failure", "account-failed", ""},
		{"unwritable home", "home-unwritable", ""},
		{"nested image volume", "image-volumes", "/srv/build agent/cache\n"},
		{"Docker query failure", "query-failed", ""},
		{"image query failure", "image-failed", ""},
		{"volume inspection failure", "volume-inspect-failed", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newShellHomeFixture(t)
			f.existing(t)
			f.write(t, test.file, strings.ReplaceAll(test.value, "@VOLUME@", shellHomeVolume(f.spec.Name, f.options.ShellUser)))
			if err := f.run(t, provider.Retained); err == nil {
				t.Fatal("unsafe manager was replaced")
			}
			for _, name := range []string{"removed", "launched"} {
				if _, err := os.Stat(filepath.Join(f.directory, name)); !os.IsNotExist(err) {
					t.Fatalf("unsafe manager reached %s: %v", name, err)
				}
			}
			if f.read(t, "data") != "retained cache\n" {
				t.Fatal("failure changed retained data")
			}
		})
	}
}

func TestRetainedShellHomeRejectsVolumeIdentityChanges(t *testing.T) {
	for _, test := range []struct{ name, old, replacement string }{
		{"driver", "local\n", "nfs\n"},
		{"driver options", "\n0\n", "\n1\n"},
		{"owner", "controller/linux/0", "other-owner"},
		{"purpose", "shell-home", "other-purpose"},
		{"user", "gitlab-runner", "other-user"},
		{"home", "/srv/build agent", "/home/gitlab-runner"},
		{"UID", "1001", "1003"},
		{"GID", "1002", "1003"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newShellHomeFixture(t)
			f.existing(t)
			f.write(t, "volume", strings.Replace(f.metadata(), test.old, test.replacement, 1))
			if err := f.run(t, provider.Retained); err == nil {
				t.Fatal("incompatible home identity was accepted")
			}
			if _, err := os.Stat(filepath.Join(f.directory, "removed")); !os.IsNotExist(err) {
				t.Fatalf("identity failure removed manager: %v", err)
			}
			if f.read(t, "data") != "retained cache\n" {
				t.Fatal("identity failure changed home contents")
			}
		})
	}
}

func TestRetainedShellHomeRejectsMissingVolumeBoundToManager(t *testing.T) {
	f := newShellHomeFixture(t)
	f.existing(t)
	if err := os.Remove(filepath.Join(f.directory, "volume")); err != nil {
		t.Fatal(err)
	}
	if err := f.run(t, provider.Retained); err == nil {
		t.Fatal("missing manager home volume was replaced")
	}
	for _, name := range []string{"created", "removed", "launched"} {
		if _, err := os.Stat(filepath.Join(f.directory, name)); !os.IsNotExist(err) {
			t.Fatalf("missing manager home volume reached %s: %v", name, err)
		}
	}
}

func TestRetainedShellHomeRejectsInvalidAccountsAndVolumeQueryFailure(t *testing.T) {
	for _, account := range []string{"", "root:1002:/srv/ci", "1001:x:/srv/ci", "1001:1002:relative", "1001:1002:/", "1001:1002:/etc/gitlab-runner", "1001:1002:/srv/ci,volume-opt=bad", "1001:1002:/srv/ci\ninjected", "1001:1002:/srv/ci\rinjected"} {
		t.Run(fmt.Sprintf("account %q", account), func(t *testing.T) {
			f := newShellHomeFixture(t)
			f.write(t, "account", account)
			if err := f.run(t, provider.Retained); err == nil {
				t.Fatal("invalid shell account was accepted")
			}
			if _, err := os.Stat(filepath.Join(f.directory, "created")); !os.IsNotExist(err) {
				t.Fatalf("invalid account created a volume: %v", err)
			}
		})
	}
	f := newShellHomeFixture(t)
	f.write(t, "volume-list-failed", "")
	if err := f.run(t, provider.Retained); err == nil {
		t.Fatal("failed volume query was treated as absence")
	}
}

func TestShellHomeVolumeIsLimitedToRetainedShellManagers(t *testing.T) {
	for _, test := range []struct {
		lifecycle provider.Lifecycle
		executor  string
	}{{provider.Disposable, "shell"}, {provider.Disposable, "docker"}, {provider.Retained, "docker"}} {
		t.Run(string(test.lifecycle)+"/"+test.executor, func(t *testing.T) {
			f := newShellHomeFixture(t)
			f.options.Executor = test.executor
			if err := f.run(t, test.lifecycle); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(f.read(t, "calls"), "volume ") || strings.Contains(f.read(t, "launch-args"), "type=volume") {
				t.Fatal("unrelated lifecycle or executor changed home-volume state")
			}
		})
	}
}

package ixlabs

import (
	"bytes"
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
	"time"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
)

func TestDisposableNeverUsesRetainedOperations(t *testing.T) {
	calls := 0
	p := rpcServer(t, func(http.ResponseWriter, rpcRequest) { calls++ })
	p.description.Lifecycle = provider.Disposable
	for _, operation := range []func(context.Context, string) error{p.Persist, p.Resume, p.Stop} {
		err := operation(context.Background(), "a")
		var failure *provider.Error
		if !errors.As(err, &failure) || failure.Kind != provider.Invalid || !failure.NoSideEffect {
			t.Fatalf("wrong lifecycle rejection: %v", err)
		}
	}
	if calls != 0 {
		t.Fatal("disposable provider called a retained operation")
	}
	p.description.Lifecycle = provider.Retained
	if err := p.Destroy(context.Background(), "a"); err == nil || calls != 0 {
		t.Fatal("retained resource destruction was accepted")
	}
}

func TestDestroyRequiresExactAcknowledgment(t *testing.T) {
	for _, test := range []struct {
		name      string
		result    any
		status    int
		wantError bool
	}{
		{"confirmed", map[string]any{"ok": true, "playId": "a"}, 200, false},
		{"unconfirmed", map[string]any{"ok": false, "playId": "a"}, 200, true},
		{"missing ID", map[string]any{"ok": true}, 200, true},
		{"wrong ID", map[string]any{"ok": true, "playId": "other"}, 200, true},
		{"lost response", nil, 500, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
				if request.Params.Name != "destroy_play" || string(request.Params.Arguments["confirm"]) != "true" || string(request.Params.Arguments["playId"]) != `"a"` {
					t.Error("wrong destroy arguments")
				}
				if test.status != 200 {
					w.WriteHeader(test.status)
					return
				}
				reply(t, w, request, test.result)
			})
			p.description.Lifecycle = provider.Disposable
			err := p.Destroy(context.Background(), "a")
			if (err != nil) != test.wantError {
				t.Fatalf("destroy: %v", err)
			}
			if test.status == 500 {
				var failure *provider.Error
				if !errors.As(err, &failure) || failure.Kind != provider.Uncertain || failure.NoSideEffect {
					t.Fatalf("lost destroy classification: %v", err)
				}
			}
		})
	}
}

func TestProfileIdentityMismatchPreventsMutation(t *testing.T) {
	for _, profile := range []any{map[string]any{}, map[string]any{"githubProfileId": "other"}, map[string]any{"gitlabProfileId": "123"}} {
		calls := 0
		p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
			calls++
			if request.Params.Name != "get_my_profile" {
				t.Error("mutation ran before identity verification")
			}
			reply(t, w, request, profile)
		})
		spec := runtimeSpec()
		request := provider.Request{Version: 1, ID: "req-1", Operation: "create", OperationID: "intent-1", Runner: &spec, Deadline: time.Now().Add(time.Second)}
		data, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		if err := provider.Serve(context.Background(), bytes.NewReader(data), &output, func() (provider.Provider, error) { return p, nil }); err != nil {
			t.Fatal(err)
		}
		var response provider.Response
		if err := provider.DecodeMessage(output.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if calls != 1 || response.Error == nil || response.Error.Kind != provider.Invalid || !response.Error.NoSideEffect {
			t.Fatalf("identity failure: %+v calls=%d", response, calls)
		}
		if _, err := p.Create(context.Background(), provider.CreateRequest{Runner: spec}); err == nil {
			t.Fatal("failed profile verification left mutation enabled")
		}
	}
}

func TestVerifiedProfileAndScopeDoNotDependOnToken(t *testing.T) {
	for _, service := range []string{"github", "gitlab", "google"} {
		p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
			reply(t, w, request, map[string]any{service + "ProfileId": "123"})
		})
		p.description.Identity = service + ":123"
		description, err := p.Describe(context.Background())
		if err != nil || description.Identity != service+":123" {
			t.Fatalf("profile: %+v %v", description, err)
		}
	}
	env := testEnv()
	env["ADAPTER_ENDPOINT"] = "https://LABS.iximiuz.com:443/mcp/"
	a, err := New(func(key string) string { return env[key] }, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	env["ADAPTER_ENDPOINT"] = "https://labs.iximiuz.com/mcp"
	env["ADAPTER_TOKEN"] = "rotated-secret"
	b, err := New(func(key string) string { return env[key] }, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if a.description.Scope != b.description.Scope || a.description.Identity != b.description.Identity {
		t.Fatal("token rotation or equivalent URL changed account scope")
	}
	for endpoint, want := range map[string]string{"https://[::1]:443/mcp/": "https://[::1]/mcp", "https://example.com/a%2Fb/": "https://example.com/a%2Fb"} {
		env["ADAPTER_ENDPOINT"] = endpoint
		p, err := New(func(key string) string { return env[key] }, time.Second)
		if err != nil || p.transport.endpoint != want {
			t.Fatalf("endpoint normalization: %v %v", p, err)
		}
	}
}

func TestAccountRateLimitCarriesRetryWindow(t *testing.T) {
	p := rpcServer(t, func(w http.ResponseWriter, _ rpcRequest) { w.Header().Set("Retry-After", "90"); w.WriteHeader(429) })
	_, err := p.Describe(context.Background())
	var failure *provider.Error
	if !errors.As(err, &failure) || failure.Kind != provider.Transient || failure.RetryAfter != 90*time.Second || !failure.NoSideEffect {
		t.Fatalf("rate limit: %v", err)
	}
}

func TestLinkedProfileAliasesCannotSplitAccountIdentity(t *testing.T) {
	for _, identity := range []string{"github:123", "gitlab:456", "google:789"} {
		t.Run(identity, func(t *testing.T) {
			calls := 0
			p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
				calls++
				if request.Params.Name != "get_my_profile" {
					t.Error("linked alias reached a mutation")
				}
				reply(t, w, request, map[string]any{"githubProfileId": "123", "gitlabProfileId": "456", "googleProfileId": "789"})
			})
			p.description.Identity = identity
			description, err := p.Describe(context.Background())
			if identity == "github:123" {
				if err != nil || description.Identity != "github:123" {
					t.Fatalf("canonical identity: %+v %v", description, err)
				}
			} else {
				var failure *provider.Error
				if !errors.As(err, &failure) || failure.Kind != provider.Invalid || !failure.NoSideEffect {
					t.Fatalf("alias verification: %v", err)
				}
				if _, err := p.Create(context.Background(), provider.CreateRequest{Runner: runtimeSpec()}); err == nil {
					t.Fatal("linked alias enabled creation")
				}
			}
			if calls != 1 {
				t.Fatalf("unexpected call count %d", calls)
			}
		})
	}
}

func TestCreateHasTokenFreeInitTaskAndPrebuiltOption(t *testing.T) {
	for _, prebuilt := range []bool{false, true} {
		p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
			if request.Params.Name != "start_play" {
				t.Error("unexpected tool")
			}
			_, hasTask := request.Params.Arguments["initTasks"]
			if hasTask == prebuilt {
				t.Error("wrong prebuilt task behavior")
			}
			encoded, err := json.Marshal(request)
			if err != nil {
				t.Error(err)
			}
			if strings.Contains(string(encoded), runtimeSpec().Token) {
				t.Error("token in startup task")
			}
			var files []struct {
				Path     string   `json:"path"`
				Content  string   `json:"content"`
				Owner    string   `json:"owner"`
				Mode     string   `json:"mode"`
				Machines []string `json:"machines"`
			}
			if err := json.Unmarshal(request.Params.Arguments["startupFiles"], &files); err != nil {
				t.Fatal(err)
			}
			if len(files) != 1 || files[0].Path != ownershipPath || files[0].Owner != "root" || files[0].Mode != "600" || len(files[0].Machines) != 1 || files[0].Machines[0] != "machine-1" {
				t.Fatalf("invalid ownership startup file: %+v", files)
			}
			var marker map[string]any
			if err := json.Unmarshal([]byte(files[0].Content), &marker); err != nil {
				t.Fatal(err)
			}
			if marker["operation_id"] != `intent-'$(touch injected)` || marker["runner_name"] != runtimeSpec().Name || marker["account_identity"] != "github:123" || marker["endpoint_scope"] != "ixlabs:test" || marker["adapter_revision"] != "1" {
				t.Fatalf("ownership marker lost identity: %+v", marker)
			}
			reply(t, w, request, map[string]any{"id": "fresh", "running": true})
		})
		p.description.Lifecycle = provider.Disposable
		raw, err := json.Marshal(PoolOptions{Playground: "custom-docker", Machine: "machine-1", Prebuilt: prebuilt})
		if err != nil {
			t.Fatal(err)
		}
		resource, err := p.Create(context.Background(), provider.CreateRequest{OperationID: `intent-'$(touch injected)`, Options: raw, Runner: runtimeSpec()})
		if err != nil || resource.ID != "fresh" {
			t.Fatalf("create: %+v %v", resource, err)
		}
	}
}

func TestCreateRequiresValidDurableOperationID(t *testing.T) {
	calls := 0
	p := rpcServer(t, func(http.ResponseWriter, rpcRequest) { calls++ })
	for _, id := range []string{"", " ", " intent-1", "intent-1 ", "intent\n1", "intent\x001", "intent\t1", strings.Repeat("x", 257)} {
		_, err := p.Create(context.Background(), provider.CreateRequest{OperationID: id, Runner: runtimeSpec()})
		var failure *provider.Error
		if !errors.As(err, &failure) || failure.Kind != provider.Invalid || !failure.NoSideEffect || calls != 0 {
			t.Fatalf("invalid operation ID reached create: %q %v calls=%d", id, err, calls)
		}
	}
}

func TestMissingBootstrapTaskFailsAndPrebuiltCanSkipIt(t *testing.T) {
	for _, prebuilt := range []bool{false, true} {
		t.Run(fmt.Sprintf("prebuilt-%v", prebuilt), func(t *testing.T) {
			calls, taskCalls := 0, 0
			p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
				switch request.Params.Name {
				case "run_shell_command":
					calls++
					code := 0
					if calls <= 2 {
						code = 10
					}
					reply(t, w, request, map[string]any{"exitCode": code})
				case "get_play_tasks":
					taskCalls++
					reply(t, w, request, map[string]any{"tasks": []any{map[string]any{"name": "other", "status": "completed"}}})
				case "write_file":
					reply(t, w, request, map[string]any{"ok": true})
				default:
					t.Error("unexpected bootstrap tool")
				}
			})
			options, err := json.Marshal(PoolOptions{Playground: "custom-docker", Machine: "machine-1", Prebuilt: prebuilt})
			if err != nil {
				t.Fatal(err)
			}
			ready, err := p.Configure(context.Background(), "a", options, runtimeSpec())
			if prebuilt {
				if err != nil || !ready || taskCalls != 0 {
					t.Fatalf("prebuilt skip: ready=%v err=%v task calls=%d", ready, err, taskCalls)
				}
			} else if err == nil || ready || calls != 2 || taskCalls != 1 {
				t.Fatalf("missing task: ready=%v err=%v commands=%d task calls=%d", ready, err, calls, taskCalls)
			}
		})
	}
}

func TestBootstrapWaitsForInitTaskAndChecksStartup(t *testing.T) {
	failedExit := 20
	for _, test := range []struct {
		status     string
		exit       *int
		wantLaunch bool
		wantError  bool
		code       string
	}{{"running", nil, false, false, ""}, {"unknown", nil, false, false, ""}, {"", nil, false, false, ""}, {"completed", nil, true, false, ""}, {"failed", nil, false, true, "ImagePullFailed"}, {"failed", &failedExit, false, true, "ImagePull_Exit20"}, {"completed", &failedExit, false, true, "ImagePull_Exit20"}} {
		t.Run(test.status, func(t *testing.T) {
			calls := 0
			p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
				switch request.Params.Name {
				case "run_shell_command":
					calls++
					code := 0
					if calls <= 2 {
						code = 10
					}
					reply(t, w, request, map[string]any{"exitCode": code})
				case "get_play_tasks":
					reply(t, w, request, map[string]any{"tasks": []any{map[string]any{"name": "init_pull_runner_image", "status": test.status, "exitCode": test.exit}}})
				case "write_file":
					reply(t, w, request, map[string]any{"ok": true})
				default:
					t.Error("unexpected bootstrap tool")
				}
			})
			ready, err := p.Configure(context.Background(), "a", nil, runtimeSpec())
			if ready != test.wantLaunch || (err != nil) != test.wantError || (calls > 2) != test.wantLaunch {
				t.Fatalf("ready=%v err=%v commands=%d", ready, err, calls)
			}
			if test.wantError {
				requireResultDiagnostic(t, err, provider.Transient, "get_play_tasks", test.code)
			}
		})
	}
}

func TestInspectShellFailsClosedOnDockerFailure(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("sh", "-c", inspectCommand("owner", 0, "exit 0"))
	command.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
	if err := command.Run(); err == nil {
		t.Fatal("Docker query failure was treated as a drained manager")
	}
}

func TestPrivateWriteLimitAndUnknownOptions(t *testing.T) {
	calls := 0
	p := rpcServer(t, func(http.ResponseWriter, rpcRequest) { calls++ })
	if err := p.write(context.Background(), "a", "docker-01", "/config", strings.Repeat("x", 46081), "0600"); err == nil || calls != 0 {
		t.Fatal("oversized secret file was submitted")
	}
	for _, raw := range []string{`null`, `{"token":"secret"}`, `{} {}`, `{"machine":""}`} {
		if err := p.ValidateOptions(json.RawMessage(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	for _, raw := range []string{`null`, `{"token":"secret"}`, `{"executor":"other"}`, `{"shell_user":"../root"}`} {
		if _, err := runtimeOptions(json.RawMessage(raw)); err == nil {
			t.Fatalf("accepted runtime %s", raw)
		}
	}
}

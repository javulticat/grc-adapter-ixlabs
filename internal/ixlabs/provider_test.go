package ixlabs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
)

type rpcRequest struct {
	ID     uint64 `json:"id"`
	Params struct {
		Name      string                     `json:"name"`
		Arguments map[string]json.RawMessage `json:"arguments"`
	} `json:"params"`
}

func rpcServer(t *testing.T, respond func(http.ResponseWriter, rpcRequest)) *Provider {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-secret" || r.Header.Get("MCP-Protocol-Version") != "2025-11-25" || r.Header.Get("Mcp-Method") != "tools/call" {
			t.Error("missing MCP authentication or protocol headers")
		}
		var request rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if r.Header.Get("Mcp-Name") != request.Params.Name {
			t.Error("tool routing header differs from body")
		}
		for _, raw := range request.Params.Arguments {
			var argument any
			if err := json.Unmarshal(raw, &argument); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if hasBlockedAccountPath(argument) {
				t.Error("outbound MCP command or file contains a firewall-blocked account path")
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		respond(w, request)
	}))
	t.Cleanup(server.Close)
	return &Provider{transport: &transport{endpoint: server.URL, token: "test-secret", protocol: "2025-11-25", http: newHTTPClient(time.Second)}, description: provider.Description{Identity: "github:123", Scope: "ixlabs:test", Lifecycle: provider.Retained, Revision: "1"}, verified: true}
}

func hasBlockedAccountPath(value any) bool {
	switch value := value.(type) {
	case string:
		return strings.Contains(value, "/etc/passwd")
	case []any:
		return slices.ContainsFunc(value, hasBlockedAccountPath)
	case map[string]any:
		for key, item := range value {
			if hasBlockedAccountPath(key) || hasBlockedAccountPath(item) {
				return true
			}
		}
	}
	return false
}

func reply(t *testing.T, w http.ResponseWriter, request rpcRequest, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{"structuredContent": value}}); err != nil {
		t.Error(err)
	}
}

func TestInventoryAndStatelessProtocol(t *testing.T) {
	p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
		if request.Params.Name != "list_plays" {
			t.Error("unexpected MCP tool")
		}
		if string(request.Params.Arguments["all"]) != "false" {
			t.Error("inventory must include current running and kept stopped resources")
		}
		reply(t, w, request, map[string]any{"plays": []any{map[string]any{"id": "a", "running": true, "playground": "docker"}, map[string]any{"id": "b", "running": false}}})
	})
	resources, err := p.List(context.Background())
	if err != nil || len(resources) != 2 || resources[0].State != provider.Running || resources[1].State != provider.Stopped {
		t.Fatalf("inventory: %v %v", resources, err)
	}
}

func TestSSEMultilineAndTextContent(t *testing.T) {
	p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, ": keepalive\n\ndata: {\n data: ignored\ndata: \"jsonrpc\":\"2.0\",\"id\":%d,\n", request.ID)
		fmt.Fprint(w, "data: \"result\":{\"content\":[{\"type\":\"text\",\"text\":\"{\\\"ok\\\":true,\\\"playId\\\":\\\"a\\\"}\"}]}}\n\n")
	})
	if err := p.Persist(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
}

func TestTransportFailuresAreClassifiedAndRedacted(t *testing.T) {
	for _, test := range []struct {
		name         string
		status       int
		body         string
		kind         provider.ErrorKind
		noSideEffect bool
		code         string
	}{
		{"server", 500, "test-secret", provider.Uncertain, false, ""},
		{"bad request", 400, "test-secret", provider.Invalid, true, ""},
		{"forbidden", 403, "test-secret", provider.Invalid, true, ""},
		{"wrong ID", 200, `{"jsonrpc":"2.0","id":999,"result":{"structuredContent":{"ok":true}}}`, provider.Uncertain, false, ""},
		{"rpc error", 200, `{"jsonrpc":"2.0","id":1,"error":{"message":"test-secret"}}`, provider.Uncertain, false, ""},
		{"invalid rpc request", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32600,"message":"test-secret"}}`, provider.Invalid, true, "JSONRPC_-32600"},
		{"missing rpc method", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"test-secret"}}`, provider.Invalid, true, "JSONRPC_-32601"},
		{"invalid rpc params", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"test-secret"}}`, provider.Invalid, true, "JSONRPC_-32602"},
		{"rpc internal error", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"test-secret"}}`, provider.Uncertain, false, "JSONRPC_-32603"},
		{"rpc null code", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":null,"message":"test-secret"}}`, provider.Uncertain, false, ""},
		{"rpc string code", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":"test-secret"}}`, provider.Uncertain, false, ""},
		{"rpc zero code", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":0,"message":"test-secret"}}`, provider.Uncertain, false, "JSONRPC_0"},
		{"rpc positive code", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":42,"message":"test-secret"}}`, provider.Uncertain, false, "JSONRPC_42"},
		{"rpc and result", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"test-secret"},"result":{}}`, provider.Uncertain, false, ""},
		{"malformed rpc error", 200, `{"jsonrpc":"2.0","id":1,"error":"test-secret"}`, provider.Uncertain, false, ""},
		{"unmatched rpc error", 200, `{"jsonrpc":"2.0","id":999,"error":{"code":-32602,"message":"test-secret"}}`, provider.Uncertain, false, ""},
		{"tool error", 200, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"test-secret"}]}}`, provider.Uncertain, false, ""},
		{"tool quota text", 200, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"quota limit reached test-secret"}]}}`, provider.Uncertain, false, ""},
		{"malformed", 200, "test-secret", provider.Uncertain, false, ""},
		{"limited", 429, "test-secret", provider.Transient, true, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := rpcServer(t, func(w http.ResponseWriter, _ rpcRequest) {
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(test.status)
				fmt.Fprint(w, test.body)
			})
			_, err := p.Create(context.Background(), provider.CreateRequest{OperationID: "intent-1", Runner: runtimeSpec()})
			var failure *provider.Error
			if !errors.As(err, &failure) || failure.Kind != test.kind || failure.NoSideEffect != test.noSideEffect || strings.Contains(err.Error(), "test-secret") {
				t.Fatalf("classification or redaction: %v", err)
			}
			if failure.Diagnostic == nil || failure.Diagnostic.Operation != "start_play" || failure.Diagnostic.HTTPStatus != test.status || failure.Diagnostic.Code != test.code || !failure.Diagnostic.Valid() {
				t.Fatalf("missing or unsafe transport diagnostic: %+v", failure.Diagnostic)
			}
			if test.status == http.StatusTooManyRequests && failure.RetryAfter != time.Minute {
				t.Fatal("diagnostic changed rate-limit backoff")
			}
		})
	}
}

func TestInvalidInventoryAndAcknowledgmentsFailClosed(t *testing.T) {
	for _, value := range []any{map[string]any{}, map[string]any{"plays": []any{map[string]any{"id": "a"}}}, map[string]any{"plays": []any{map[string]any{"id": "a", "running": false}, map[string]any{"id": "a", "running": true}}}, map[string]any{"plays": []any{}, "nextCursor": "more"}, map[string]any{"plays": []any{}, "complete": false}, map[string]any{"plays": []any{}, "hasMore": true}} {
		p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) { reply(t, w, request, value) })
		_, err := p.List(context.Background())
		var failure *provider.Error
		if !errors.As(err, &failure) || failure.Diagnostic == nil || failure.Diagnostic.Operation != "list_plays" || failure.Diagnostic.HTTPStatus != http.StatusOK || failure.Diagnostic.Code == "" || failure.Kind != provider.Transient || failure.NoSideEffect {
			t.Fatalf("invalid inventory lacks a safe diagnostic: %v", err)
		}
	}
	p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) { reply(t, w, request, map[string]any{"ok": false}) })
	if err := p.Stop(context.Background(), "a"); err == nil {
		t.Fatal("unconfirmed stop was accepted")
	}
}

func runtimeSpec() provider.RunnerSpec {
	return provider.RunnerSpec{Name: "controller/linux/0", GitLabURL: "https://gitlab.example.com/subpath", Token: "glrt-test-secret", Options: json.RawMessage(`{"image":"gitlab/gitlab-runner:test@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","executor":"docker","job_image":"alpine:test","shell_user":"gitlab-runner"}`), Jobs: 3, Revision: "test-revision"}
}

func TestRuntimeOptionsNullImageUsesDefault(t *testing.T) {
	want, err := runtimeOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	const jobImage = "alpine:test"
	want.JobImage = jobImage
	got, err := runtimeOptions(json.RawMessage(`{"image":null,"job_image":"` + jobImage + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("runtime options = %+v, want %+v", got, want)
	}
}

func TestRunnerConfigurationAndStartupKeepTokenOutOfCommands(t *testing.T) {
	commands, written := []string{}, ""
	commandCalls := 0
	p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
		switch request.Params.Name {
		case "run_shell_command":
			commandCalls++
			var command string
			if err := json.Unmarshal(request.Params.Arguments["cmd"], &command); err != nil {
				t.Error(err)
			}
			commands = append(commands, command)
			code := 0
			if commandCalls == 1 {
				code = 10
			}
			reply(t, w, request, map[string]any{"exitCode": code, "timedOut": false})
		case "get_play_tasks":
			reply(t, w, request, map[string]any{"tasks": []any{map[string]any{"name": "init_pull_runner_image", "status": "success"}}})
		case "write_file":
			var mode, owner string
			if err := json.Unmarshal(request.Params.Arguments["content"], &written); err != nil {
				t.Error(err)
			}
			if err := json.Unmarshal(request.Params.Arguments["mode"], &mode); err != nil {
				t.Error(err)
			}
			if err := json.Unmarshal(request.Params.Arguments["user"], &owner); err != nil {
				t.Error(err)
			}
			if mode != "0600" || owner != "root" {
				t.Error("configuration file was not private")
			}
			reply(t, w, request, map[string]any{"ok": true})
		default:
			t.Error("unexpected tool")
			w.WriteHeader(400)
		}
	})
	spec := runtimeSpec()
	ready, err := p.Configure(context.Background(), "a", nil, spec)
	if err != nil || !ready {
		t.Fatalf("startup: %v %v", ready, err)
	}
	if slices.ContainsFunc(commands, func(command string) bool { return strings.Contains(command, spec.Token) }) {
		t.Fatal("runner token appeared in a shell command")
	}
	var parsed struct {
		Concurrent int `toml:"concurrent"`
		Runners    []struct {
			URL      string `toml:"url"`
			Token    string `toml:"token"`
			Executor string `toml:"executor"`
			Limit    int    `toml:"limit"`
		} `toml:"runners"`
	}
	if err := toml.Unmarshal([]byte(written), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Concurrent != 3 || len(parsed.Runners) != 1 || parsed.Runners[0].URL != spec.GitLabURL || parsed.Runners[0].Token != spec.Token || parsed.Runners[0].Limit != 3 {
		t.Fatal("runner configuration lost URL, token, or concurrency")
	}
}

func TestMCPCommandsAndFilesAvoidBlockedAccountPath(t *testing.T) {
	for _, lifecycle := range []provider.Lifecycle{provider.Retained, provider.Disposable} {
		for _, executor := range []string{"shell", "docker"} {
			t.Run(string(lifecycle)+"/"+executor, func(t *testing.T) {
				commands, files, startup := 0, 0, 0
				p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
					switch request.Params.Name {
					case "start_play":
						if request.Params.Arguments["startupFiles"] == nil || request.Params.Arguments["initTasks"] == nil {
							t.Error("creation did not exercise startup files and init commands")
						}
						startup++
						reply(t, w, request, map[string]any{"id": "a", "running": true})
					case "run_shell_command":
						commands++
						var command string
						if err := json.Unmarshal(request.Params.Arguments["cmd"], &command); err != nil {
							t.Error(err)
						}
						code := 0
						if strings.HasPrefix(command, "set -eu\nCONTAINER=") && strings.Contains(command, "org.gitlab-runner-controller.revision") {
							code = 10
						}
						if strings.Contains(command, "image_available()") && !strings.Contains(command, "nohup") {
							code = 10
						}
						reply(t, w, request, map[string]any{"exitCode": code})
					case "get_play_tasks":
						reply(t, w, request, map[string]any{"tasks": []any{map[string]any{"name": "init_pull_runner_image", "status": "success"}}})
					case "write_file":
						files++
						reply(t, w, request, map[string]any{"ok": true})
					case "restart_play":
						reply(t, w, request, map[string]any{"id": "a", "running": true})
					case "persist_play", "stop_play", "destroy_play":
						reply(t, w, request, map[string]any{"ok": true, "playId": "a"})
					default:
						t.Errorf("unexpected MCP tool %s", request.Params.Name)
						w.WriteHeader(http.StatusBadRequest)
					}
				})
				p.description.Lifecycle = lifecycle
				spec := runtimeSpec()
				spec.Options = json.RawMessage(fmt.Sprintf(`{"executor":%q}`, executor))
				if _, err := p.Create(t.Context(), provider.CreateRequest{OperationID: "intent-1", Runner: spec}); err != nil {
					t.Fatal(err)
				}
				if ready, err := p.Configure(t.Context(), "a", nil, spec); err != nil || !ready {
					t.Fatalf("configuration did not exercise launcher and file upload: ready=%v error=%v", ready, err)
				}
				if healthy, err := p.Healthy(t.Context(), "a", nil, spec.Name); err != nil || !healthy {
					t.Fatalf("health: %v %v", healthy, err)
				}
				if drained, err := p.Drain(t.Context(), "a", nil, spec.Name); err != nil || !drained {
					t.Fatalf("drain: %v %v", drained, err)
				}
				operations := []func(context.Context, string) error{p.Destroy}
				if lifecycle == provider.Retained {
					operations = []func(context.Context, string) error{p.Persist, p.Stop, p.Resume}
				}
				for _, operation := range operations {
					if err := operation(t.Context(), "a"); err != nil {
						t.Fatal(err)
					}
				}
				if commands < 6 || files != 1 || startup != 1 {
					t.Fatal("payload audit did not exercise all command and file paths")
				}
			})
		}
	}
}

func TestDrainFailsClosedOnDockerOrOwnershipFailure(t *testing.T) {
	for _, code := range []int{0, 10, 20, 1} {
		p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
			reply(t, w, request, map[string]any{"exitCode": code})
		})
		drained, err := p.Drain(context.Background(), "a", nil, "controller/linux/0")
		if (code == 0) != drained || ((code == 1 || code == 20) != (err != nil)) {
			t.Fatalf("exit %d: %v %v", code, drained, err)
		}
	}
}

func TestGeneratedShellIsValidAndEscapesOperatorValues(t *testing.T) {
	spec := runtimeSpec()
	options, _ := runtimeOptions(spec.Options)
	options.Image = "image:'; touch /tmp/should-not-exist; '"
	for _, script := range []string{launcher(spec, options, provider.Retained), imagePreparationCommand(options.Image, options.Image), inspectCommand(spec.Name, 10, `exit 10`)} {
		command := exec.Command("sh", "-n")
		command.Stdin = strings.NewReader(script)
		if result, err := command.CombinedOutput(); err != nil {
			t.Fatalf("invalid generated shell: %s %v", result, err)
		}
	}
	if !strings.Contains(launcher(spec, options, provider.Retained), "IMAGE="+quote(options.Image)) || strings.Contains(launcher(spec, options, provider.Retained), spec.Token) {
		t.Fatal("unsafe shell interpolation")
	}
}

func TestProviderOptionsRejectUnsafeValues(t *testing.T) {
	for _, test := range []struct{ key, value string }{{"ADAPTER_ENDPOINT", "http://example.com"}, {"ADAPTER_ENDPOINT", "https://user:secret@example.com"}, {"ADAPTER_ENDPOINT", "https://example.com:70000"}, {"ADAPTER_PROTOCOL_VERSION", "bad\nheader"}, {"ADAPTER_ACCOUNT_ID", "unknown:123"}, {"ADAPTER_LIFECYCLE", ""}, {"ADAPTER_TOKEN", "bad\nsecret"}} {
		env := testEnv()
		env[test.key] = test.value
		if _, err := New(func(key string) string { return env[key] }, time.Second); err == nil {
			t.Fatalf("accepted unsafe %s", test.key)
		}
	}
}

func testEnv() map[string]string {
	return map[string]string{"ADAPTER_TOKEN": "test-secret", "ADAPTER_ACCOUNT_ID": "github:123", "ADAPTER_LIFECYCLE": "retained"}
}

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
		respond(w, request)
	}))
	t.Cleanup(server.Close)
	return &Provider{transport: &transport{endpoint: server.URL, token: "test-secret", protocol: "2025-11-25", http: newHTTPClient(time.Second)}, description: provider.Description{Identity: "github:123", Scope: "ixlabs:test", Lifecycle: provider.Retained, Revision: "1"}, verified: true}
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
	}{
		{"server", 500, "test-secret", provider.Uncertain, false},
		{"bad request", 400, "test-secret", provider.Invalid, true},
		{"wrong ID", 200, `{"jsonrpc":"2.0","id":999,"result":{"structuredContent":{"ok":true}}}`, provider.Uncertain, false},
		{"rpc error", 200, `{"jsonrpc":"2.0","id":1,"error":{"message":"test-secret"}}`, provider.Uncertain, false},
		{"invalid rpc request", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32600,"message":"test-secret"}}`, provider.Invalid, true},
		{"missing rpc method", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"test-secret"}}`, provider.Invalid, true},
		{"invalid rpc params", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"test-secret"}}`, provider.Invalid, true},
		{"rpc internal error", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"test-secret"}}`, provider.Uncertain, false},
		{"tool error", 200, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"test-secret"}]}}`, provider.Uncertain, false},
		{"tool quota text", 200, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"quota limit reached test-secret"}]}}`, provider.Uncertain, false},
		{"malformed", 200, "test-secret", provider.Uncertain, false},
		{"limited", 429, "test-secret", provider.Transient, true},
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
		})
	}
}

func TestInvalidInventoryAndAcknowledgmentsFailClosed(t *testing.T) {
	for _, value := range []any{map[string]any{}, map[string]any{"plays": []any{map[string]any{"id": "a"}}}, map[string]any{"plays": []any{map[string]any{"id": "a", "running": false}, map[string]any{"id": "a", "running": true}}}, map[string]any{"plays": []any{}, "nextCursor": "more"}, map[string]any{"plays": []any{}, "complete": false}, map[string]any{"plays": []any{}, "hasMore": true}} {
		p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) { reply(t, w, request, value) })
		if _, err := p.List(context.Background()); err == nil {
			t.Fatal("invalid inventory was accepted")
		}
	}
	p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) { reply(t, w, request, map[string]any{"ok": false}) })
	if err := p.Stop(context.Background(), "a"); err == nil {
		t.Fatal("unconfirmed stop was accepted")
	}
}

func runtimeSpec() provider.RunnerSpec {
	return provider.RunnerSpec{Name: "controller/linux/0", GitLabURL: "https://gitlab.example.com/subpath", Token: "glrt-test-secret", Options: json.RawMessage(`{"image":"gitlab/gitlab-runner:test","executor":"docker","job_image":"alpine:test","shell_user":"gitlab-runner"}`), Jobs: 3, Revision: "test-revision"}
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
	for _, script := range []string{launcher(spec, options, provider.Retained), imagePreparationCommand(options.Image), inspectCommand(spec.Name, 10, `exit 10`)} {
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

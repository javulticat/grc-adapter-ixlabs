package ixlabs

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
)

func requireResultDiagnostic(t *testing.T, err error, kind provider.ErrorKind, tool, code string) {
	t.Helper()
	var failure *provider.Error
	if !errors.As(err, &failure) || failure.Kind != kind || failure.NoSideEffect || failure.RetryAfter != 0 {
		t.Fatalf("result failure changed category or side-effect guarantees: %v", err)
	}
	want := provider.Diagnostic{Operation: tool, HTTPStatus: http.StatusOK, Code: code}
	if failure.Diagnostic == nil || *failure.Diagnostic != want || !failure.Diagnostic.Valid() {
		t.Fatalf("result diagnostic = %+v, want %+v", failure.Diagnostic, want)
	}
	for _, private := range []string{"private-result-data", "test-secret"} {
		if strings.Contains(err.Error(), private) {
			t.Fatal("result error exposed provider output or a secret")
		}
	}
}

func TestRuntimeCommandExitDiagnostics(t *testing.T) {
	for _, test := range []struct {
		stage, action string
		failedCommand int
		missingImage  bool
	}{
		{"RunnerHealth", "healthy", 1, false},
		{"RunnerDrain", "drain", 1, false},
		{"RunnerHealthCheck", "configure", 1, false},
		{"RunnerImageInspection", "configure", 2, false},
		{"ConfigurationDirectory", "configure", 3, false},
		{"RunnerStartup", "configure", 4, false},
		{"RunnerImagePreparation", "configure", 3, true},
	} {
		t.Run(test.stage, func(t *testing.T) {
			commands := 0
			p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
				switch request.Params.Name {
				case "run_shell_command":
					commands++
					code := 0
					if test.action == "configure" && (commands == 1 || (test.missingImage && commands == 2)) {
						code = 10
					}
					if commands == test.failedCommand {
						code = 20
					}
					reply(t, w, request, map[string]any{"exitCode": code, "stdout": "private-result-data", "stderr": "test-secret"})
				case "get_play_tasks":
					reply(t, w, request, map[string]any{"tasks": []any{map[string]any{"name": "init_pull_runner_image", "status": "success"}}})
				case "write_file":
					reply(t, w, request, map[string]any{"ok": true})
				default:
					t.Errorf("unexpected MCP tool %s", request.Params.Name)
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			var err error
			switch test.action {
			case "healthy":
				_, err = p.Healthy(t.Context(), "a", nil, runtimeSpec().Name)
			case "drain":
				_, err = p.Drain(t.Context(), "a", nil, runtimeSpec().Name)
			case "configure":
				_, err = p.Configure(t.Context(), "a", nil, runtimeSpec())
			}
			requireResultDiagnostic(t, err, provider.Transient, "run_shell_command", test.stage+"_Exit20")
		})
	}
}

func TestCommandTimeoutAndMissingStatusDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name, code string
		result     map[string]any
	}{
		{"timeout", "CommandTimedOut", map[string]any{"timedOut": true, "exitCode": 0}},
		{"missing status", "ExitStatusMissing", map[string]any{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
				test.result["stdout"], test.result["stderr"] = "private-result-data", "test-secret"
				reply(t, w, request, test.result)
			})
			_, err := p.Healthy(t.Context(), "a", nil, runtimeSpec().Name)
			requireResultDiagnostic(t, err, provider.Transient, "run_shell_command", test.code)
		})
	}
}

func TestSemanticResultDiagnostics(t *testing.T) {
	for _, test := range []struct {
		tool, action, code string
		kind               provider.ErrorKind
		result             any
	}{
		{"start_play", "create", "InvalidResource", provider.Uncertain, map[string]any{"id": "private-result-data"}},
		{"restart_play", "resume", "ResourceIDMismatch", provider.Transient, map[string]any{"id": "private-result-data", "running": true}},
		{"stop_play", "stop", "LifecycleUnconfirmed", provider.Transient, map[string]any{"ok": false, "playId": "private-result-data"}},
		{"write_file", "write", "WriteUnconfirmed", provider.Transient, map[string]any{"ok": false}},
	} {
		t.Run(test.action, func(t *testing.T) {
			p := rpcServer(t, func(w http.ResponseWriter, request rpcRequest) {
				if request.Params.Name != test.tool {
					t.Errorf("unexpected MCP tool %s", request.Params.Name)
				}
				reply(t, w, request, test.result)
			})
			var err error
			switch test.action {
			case "create":
				_, err = p.Create(t.Context(), provider.CreateRequest{OperationID: "intent-1", Runner: runtimeSpec()})
			case "resume":
				err = p.Resume(t.Context(), "a")
			case "stop":
				err = p.Stop(t.Context(), "a")
			case "write":
				err = p.write(t.Context(), "a", "docker-01", "/config", "test-secret", "0600")
			}
			requireResultDiagnostic(t, err, test.kind, test.tool, test.code)
		})
	}
}

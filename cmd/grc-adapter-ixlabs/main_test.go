package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
)

func TestExecutableProtocolAndLocalCheck(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "adapter")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %s %v", output, err)
	}
	calls := []string{}
	var startupFailure atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private-test-token" {
			t.Error("missing adapter credential")
		}
		var request struct {
			ID     uint64 `json:"id"`
			Params struct {
				Name      string                     `json:"name"`
				Arguments map[string]json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		calls = append(calls, request.Params.Name)
		var result any
		switch request.Params.Name {
		case "get_my_profile":
			result = map[string]any{"githubProfileId": "123"}
		case "list_plays":
			result = map[string]any{"plays": []any{}}
		case "write_file":
			result = map[string]any{"ok": true}
		case "run_shell_command":
			if startupFailure.Load() {
				var command string
				if err := json.Unmarshal(request.Params.Arguments["cmd"], &command); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				code := 0
				if strings.HasPrefix(command, "set -eu\nCONTAINER=") {
					code = 10
				}
				if strings.Contains(command, "docker run -d") {
					code = 20
				}
				result = map[string]any{"exitCode": code, "stdout": "private-body-marker private-test-token", "stderr": "glrt-wire-secret"}
				break
			}
			w.Header().Set("Server", "cloudflare")
			w.Header().Set("Cf-Ray", "private-test-ray")
			w.WriteHeader(http.StatusForbidden)
			if _, err := w.Write([]byte("Sorry, you have been blocked. Cloudflare Ray ID: private-test-ray private-test-token glrt-wire-secret private-body-marker")); err != nil {
				t.Error("write fixture firewall response")
			}
			return
		default:
			t.Error("unexpected mutation")
			w.WriteHeader(400)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{"structuredContent": result}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	certPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	env := []string{"ADAPTER_TOKEN=private-test-token", "ADAPTER_ACCOUNT_ID=github:123", "ADAPTER_LIFECYCLE=disposable", "ADAPTER_ENDPOINT=" + server.URL, "SSL_CERT_FILE=" + certPath}
	run := func(request provider.Request) provider.Response {
		t.Helper()
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		command := exec.Command(binary)
		command.Env = env
		command.Stdin = bytes.NewReader(encoded)
		var stderr bytes.Buffer
		command.Stderr = &stderr
		output, err := command.Output()
		if err != nil {
			t.Fatalf("protocol exit: %v", err)
		}
		for _, private := range []string{"private-test-token", "glrt-wire-secret", "private-test-ray", "private-body-marker"} {
			if strings.Contains(string(output)+stderr.String(), private) {
				t.Fatal("private provider data escaped the adapter")
			}
		}
		var response provider.Response
		if err := provider.DecodeMessage(output, &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	check := exec.Command(binary, "check")
	check.Env = env
	if output, err := check.CombinedOutput(); err != nil || strings.Contains(string(output), "private-test-token") {
		t.Fatalf("local check: %s %v", output, err)
	}
	if len(calls) != 0 {
		t.Fatal("check contacted the service")
	}
	request := provider.Request{Version: 1, ID: "subprocess-1", Operation: "list", Deadline: time.Now().Add(10 * time.Second), Expected: provider.Description{Identity: "github:123", Lifecycle: provider.Disposable}}
	response := run(request)
	if response.ID != request.ID || response.Operation != "list" || response.Error != nil || response.Complete == nil || !*response.Complete || response.Resources == nil || len(response.Resources) != 0 || !response.Description.AbsenceConfirmsDestroy {
		t.Fatalf("protocol response: %+v", response)
	}
	if !strings.HasPrefix(response.Description.Revision, "v0.1.2+") || !strings.HasSuffix(response.Description.Revision, ".sdk.v0.1.1") {
		t.Fatal("subprocess reported an incorrect adapter or SDK version")
	}
	if strings.Join(calls, ",") != "get_my_profile,list_plays" {
		t.Fatalf("unexpected calls: %v", calls)
	}
	request.Operation = "persist"
	request.ResourceID = "a"
	response = run(request)
	if response.Error == nil || response.Error.Kind != provider.Invalid || strings.Join(calls, ",") != "get_my_profile,list_plays,get_my_profile" {
		t.Fatal("subprocess accepted retained operation for a disposable account")
	}
	request.Operation = "configure"
	request.Runner = &provider.RunnerSpec{Name: "controller/linux/0", GitLabURL: "https://gitlab.example.test", Token: "glrt-wire-secret", Jobs: 1, Revision: "test-revision", Options: json.RawMessage(`{"executor":"shell"}`)}
	response = run(request)
	if response.Operation != "configure" || response.Error == nil || response.Error.Kind != provider.Invalid || !response.Error.NoSideEffect || response.Error.Stage != "operation" || response.Error.Diagnostic == nil || *response.Error.Diagnostic != (provider.Diagnostic{Operation: "run_shell_command", HTTPStatus: http.StatusForbidden, Code: "CloudflareFirewallBlock"}) {
		t.Fatalf("subprocess lost the failing MCP tool or firewall diagnostic: %+v", response.Error)
	}
	startupFailure.Store(true)
	response = run(request)
	if response.Operation != "configure" || response.Error == nil || response.Error.Kind != provider.Transient || response.Error.NoSideEffect || response.Error.Stage != "operation" || response.Error.Diagnostic == nil || *response.Error.Diagnostic != (provider.Diagnostic{Operation: "run_shell_command", HTTPStatus: http.StatusOK, Code: "RunnerStartup_Exit20"}) {
		t.Fatalf("subprocess lost the adapter startup failure diagnostic: %+v", response.Error)
	}
	request.Runner.Jobs = 0
	response = run(request)
	if response.Error == nil || response.Error.Kind != provider.Invalid || !response.Error.NoSideEffect || response.Error.Diagnostic == nil || *response.Error.Diagnostic != (provider.Diagnostic{Operation: "runtime", Code: "InvalidRunnerSpec"}) {
		t.Fatalf("subprocess lost the local validation diagnostic: %+v", response.Error)
	}
}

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
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private-test-token" {
			t.Error("missing adapter credential")
		}
		var request struct {
			ID     uint64 `json:"id"`
			Params struct {
				Name string `json:"name"`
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
	check := exec.Command(binary, "check")
	check.Env = env
	if output, err := check.CombinedOutput(); err != nil || strings.Contains(string(output), "private-test-token") {
		t.Fatalf("local check: %s %v", output, err)
	}
	if len(calls) != 0 {
		t.Fatal("check contacted the service")
	}
	request := provider.Request{Version: 1, ID: "subprocess-1", Operation: "list", Deadline: time.Now().Add(10 * time.Second), Expected: provider.Description{Identity: "github:123", Lifecycle: provider.Disposable}}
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
		t.Fatalf("protocol exit: %s %v", stderr.String(), err)
	}
	var response provider.Response
	if err := provider.DecodeMessage(output, &response); err != nil {
		t.Fatal(err)
	}
	if response.ID != request.ID || response.Operation != "list" || response.Error != nil || response.Complete == nil || !*response.Complete || response.Resources == nil || len(response.Resources) != 0 || !response.Description.AbsenceConfirmsDestroy {
		t.Fatalf("protocol response: %+v", response)
	}
	if strings.Join(calls, ",") != "get_my_profile,list_plays" {
		t.Fatalf("unexpected calls: %v", calls)
	}
	if strings.Contains(string(output)+stderr.String(), "private-test-token") {
		t.Fatal("credential escaped the adapter")
	}
	request.Operation = "persist"
	request.ResourceID = "a"
	encoded, err = json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	command = exec.Command(binary)
	command.Env = env
	command.Stdin = bytes.NewReader(encoded)
	output, err = command.Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.DecodeMessage(output, &response); err != nil {
		t.Fatal(err)
	}
	if response.Error == nil || response.Error.Kind != provider.Invalid || strings.Join(calls, ",") != "get_my_profile,list_plays,get_my_profile" {
		t.Fatal("subprocess accepted retained operation for a disposable account")
	}
}

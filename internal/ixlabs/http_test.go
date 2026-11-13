package ixlabs

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
)

func TestRetryDelay(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	for _, test := range []struct {
		value, reset string
		want         time.Duration
	}{{"30", "", 30 * time.Second}, {"0", "", time.Second}, {"999999999999999", "", 24 * time.Hour}, {now.Add(2 * time.Minute).Format(http.TimeFormat), "", 2 * time.Minute}, {"invalid", "1800000045", 45 * time.Second}, {"-1", "", 0}, {"invalid", "", 0}} {
		if got := retryDelay(http.Header{"Retry-After": {test.value}, "Ratelimit-Reset": {test.reset}}, now); got != test.want {
			t.Fatalf("%q got %v want %v", test.value, got, test.want)
		}
	}
}

func TestCloudflareDiagnosticsExcludeBodiesAndProxyMetadata(t *testing.T) {
	for _, test := range []struct {
		name, server, ray, mitigated, body, code string
		status                                   int
	}{
		{name: "firewall", status: 403, server: "cloudflare", ray: "private-ray", body: "Sorry, you have been blocked. Cloudflare Ray ID: private-ray private-body", code: "CloudflareFirewallBlock"},
		{name: "access rule", status: 403, server: "cloudflare", body: `<span class="cf-error-code">1020</span> Access denied. Cloudflare private-body`, code: "Cloudflare1020"},
		{name: "challenge", status: 403, mitigated: "challenge", body: "private-body", code: "CloudflareChallenge"},
		{name: "origin denial behind proxy", status: 403, server: "cloudflare", ray: "private-ray", body: "Access denied private-body"},
		{name: "unverified page", status: 403, body: "Sorry, you have been blocked. Cloudflare Ray ID: private-ray"},
		{name: "wrong status", status: 500, server: "cloudflare", mitigated: "challenge", body: "Sorry, you have been blocked. Cloudflare Ray ID: private-ray"},
		{name: "oversized page", status: 403, server: "cloudflare", body: "Sorry, you have been blocked. Cloudflare Ray ID: private-ray" + strings.Repeat("x", 32<<10)},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := rpcServer(t, func(w http.ResponseWriter, _ rpcRequest) {
				w.Header().Set("Server", test.server)
				w.Header().Set("Cf-Ray", test.ray)
				w.Header().Set("Cf-Mitigated", test.mitigated)
				w.WriteHeader(test.status)
				if _, err := fmt.Fprint(w, test.body); err != nil {
					t.Error("write fixture response")
				}
			})
			_, err := p.Create(t.Context(), provider.CreateRequest{OperationID: "intent-1", Runner: runtimeSpec()})
			var failure *provider.Error
			if !errors.As(err, &failure) || failure.Diagnostic == nil || failure.Diagnostic.Code != test.code || failure.Diagnostic.Operation != "start_play" || failure.Diagnostic.HTTPStatus != test.status {
				t.Fatalf("unexpected firewall diagnostic: %v", err)
			}
			if failure.NoSideEffect != (test.status == 403) || (test.status == 403 && failure.Kind != provider.Invalid) || (test.status == 500 && failure.Kind != provider.Uncertain) {
				t.Fatal("firewall detection changed mutation uncertainty")
			}
			if strings.Contains(err.Error(), "private-") {
				t.Fatal("diagnostic exposed a body or proxy identifier")
			}
		})
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("private-network-error")
}

type failingResponseBody struct{}

func (failingResponseBody) Read([]byte) (int, error) { return 0, errors.New("private-body-error") }
func (failingResponseBody) Close() error             { return nil }

func TestDiagnosticReadAndNetworkFailuresPreserveClassification(t *testing.T) {
	response := &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Server": {"cloudflare"}}, Body: failingResponseBody{}}
	if code := cloudflareCode(response); code != "" {
		t.Fatalf("unreadable optional page produced code %q", code)
	}
	transport := &transport{endpoint: "https://example.test/mcp", http: &http.Client{Transport: failingTransport{}}}
	var result any
	err := transport.call(t.Context(), "start_play", map[string]any{}, &result)
	var failure *provider.Error
	if !errors.As(err, &failure) || failure.Kind != provider.Uncertain || failure.NoSideEffect || failure.Diagnostic == nil || failure.Diagnostic.Operation != "start_play" || failure.Diagnostic.HTTPStatus != 0 || failure.Diagnostic.Code != "" || strings.Contains(err.Error(), "private-") {
		t.Fatalf("network error lost uncertainty or exposed private text: %v", err)
	}
}

func TestCredentialsNeverFollowRedirect(t *testing.T) {
	called := false
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	request, err := http.NewRequest(http.MethodPost, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer secret")
	response, err := newHTTPClient(time.Second).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if called || response.StatusCode != http.StatusTemporaryRedirect {
		t.Fatal("credential-bearing redirect was followed")
	}
}

func TestReadBodyLimitAndSSEValidation(t *testing.T) {
	response := &http.Response{Body: io.NopCloser(strings.NewReader("12345"))}
	if _, err := readBody(response, 4); err == nil {
		t.Fatal("oversized response accepted")
	}
	for _, body := range []string{"data: not-json\n\n", "data: {\"id\":2}\n\n", "data: {\"id\":1}\n\ndata: {\"id\":1}\n\n"} {
		if _, err := sseResponse([]byte(body), 1); err == nil {
			t.Fatal("invalid SSE accepted")
		}
	}
}

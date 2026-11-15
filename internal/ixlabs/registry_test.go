package ixlabs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
)

const registryDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func registryFixture(t *testing.T, p *Provider, respond http.HandlerFunc) {
	t.Helper()
	server := httptest.NewTLSServer(respond)
	t.Cleanup(server.Close)
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	original := p.transport.http.Transport
	p.transport.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.String(), p.transport.endpoint) {
			return original.RoundTrip(r)
		}
		if r.Header.Get("Authorization") == "Bearer test-secret" {
			t.Error("MCP credential sent to registry")
		}
		if strings.Contains(r.URL.Path, "/manifests/") && r.Method != http.MethodHead {
			t.Error("digest check downloaded a manifest")
		}
		cloned := r.Clone(r.Context())
		cloned.Host = r.URL.Host
		cloned.URL.Scheme, cloned.URL.Host = endpoint.Scheme, endpoint.Host
		response, err := server.Client().Transport.RoundTrip(cloned)
		if response != nil {
			response.Request = r
		}
		return response, err
	})
}

func manifestHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
	w.Header().Set("Content-Length", "123")
	w.Header().Set("Docker-Content-Digest", registryDigest)
}

func TestRegistryDigestUsesOnlyManifestHEADAndNormalizesReferences(t *testing.T) {
	for _, test := range []struct{ image, host, path, target string }{
		{"ubuntu", "registry-1.docker.io", "/v2/library/ubuntu/manifests/latest", "docker.io/library/ubuntu"},
		{"gitlab/gitlab-runner:lts", "registry-1.docker.io", "/v2/gitlab/gitlab-runner/manifests/lts", "docker.io/gitlab/gitlab-runner"},
		{"index.docker.io/library/ubuntu:lts", "registry-1.docker.io", "/v2/library/ubuntu/manifests/lts", "docker.io/library/ubuntu"},
		{"registry.example.test:5443/team/nested/runner", "registry.example.test:5443", "/v2/team/nested/runner/manifests/latest", "registry.example.test:5443/team/nested/runner"},
	} {
		t.Run(test.image, func(t *testing.T) {
			p := rpcServer(t, func(http.ResponseWriter, rpcRequest) { t.Error("unexpected MCP call") })
			heads := 0
			registryFixture(t, p, func(w http.ResponseWriter, r *http.Request) {
				if r.Host != test.host {
					t.Error("incorrect registry host")
				}
				if r.URL.Path == "/v2/" && r.Method == http.MethodGet {
					return
				}
				if r.URL.Path != test.path || r.Method != http.MethodHead {
					t.Error("unexpected registry operation")
				}
				if !strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.index.v1+json") || !strings.Contains(r.Header.Get("Accept"), "application/vnd.docker.distribution.manifest.list.v2+json") {
					t.Error("digest check omitted multi-platform media types")
				}
				heads++
				manifestHeaders(w)
			})
			target, err := p.resolveImage(t.Context(), test.image)
			if err != nil || target != test.target+"@"+registryDigest || heads != 1 {
				t.Fatalf("target=%q err=%v heads=%d", target, err, heads)
			}
		})
	}
}

func TestRegistryDigestUsesAnonymousBearerChallenge(t *testing.T) {
	p := rpcServer(t, func(http.ResponseWriter, rpcRequest) { t.Error("unexpected MCP call") })
	tokens, heads := 0, 0
	registryFixture(t, p, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			tokens++
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" || r.URL.Query().Get("scope") != "repository:team/runner:pull" || r.URL.Query().Get("account") != "" {
				t.Error("registry token exchange is not anonymous or has an incorrect scope")
			}
			if err := json.NewEncoder(w).Encode(map[string]string{"token": "anonymous-registry-token"}); err != nil {
				t.Error(err)
			}
		case "/v2/team/runner/manifests/lts":
			heads++
			if r.Header.Get("Authorization") == "" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="https://registry.example.test/token",service="registry.example.test"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Method != http.MethodHead || r.Header.Get("Authorization") != "Bearer anonymous-registry-token" {
				t.Error("manifest HEAD did not use its anonymous registry token")
			}
			manifestHeaders(w)
		default:
			t.Error("unexpected registry operation")
		}
	})
	_, err := p.resolveImage(t.Context(), "registry.example.test/team/runner:lts")
	if err != nil || tokens != 1 || heads != 2 {
		t.Fatalf("anonymous HEAD: err=%v tokens=%d heads=%d", err, tokens, heads)
	}
}

func TestRegistryDigestFailuresNeverFetchManifestsAndStayRedacted(t *testing.T) {
	for _, status := range []int{200, 401, 404, 405, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			p := rpcServer(t, func(http.ResponseWriter, rpcRequest) { t.Error("unexpected MCP call") })
			heads := 0
			registryFixture(t, p, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/" {
					return
				}
				heads++
				w.WriteHeader(status)
			})
			_, err := p.resolveImage(t.Context(), "registry.example.test/team/runner:lts")
			var failure *provider.Error
			if !errors.As(err, &failure) || failure.Kind != provider.Transient || failure.NoSideEffect || failure.Diagnostic == nil || !failure.Diagnostic.Valid() || failure.Diagnostic.Operation != "registry_head" || failure.Diagnostic.Code != "RunnerImageRefreshFailed" || heads != 1 {
				t.Fatalf("registry failure: err=%v heads=%d", err, heads)
			}
			if status != 200 && failure.Diagnostic.HTTPStatus != status {
				t.Error("registry failure lost HTTP status")
			}
			if strings.Contains(err.Error(), "registry.example.test") {
				t.Error("registry diagnostic exposed the configured reference")
			}
		})
	}
}

func TestRegistryDigestHonorsRequestDeadline(t *testing.T) {
	p := rpcServer(t, func(http.ResponseWriter, rpcRequest) { t.Error("unexpected MCP call") })
	registryFixture(t, p, func(http.ResponseWriter, *http.Request) { t.Error("unexpected registry request") })
	p.transport.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, errors.New("private-network-error")
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err := p.resolveImage(ctx, "registry.example.test/team/runner:lts")
	if err == nil || strings.Contains(err.Error(), "private-network-error") {
		t.Fatalf("deadline failure lost redaction: %v", err)
	}
}

func TestRegistryNeverDowngradesPrivateAddressesToHTTP(t *testing.T) {
	p := rpcServer(t, func(http.ResponseWriter, rpcRequest) { t.Error("unexpected MCP call") })
	registryFixture(t, p, func(http.ResponseWriter, *http.Request) { t.Error("unexpected registry request") })
	requests := 0
	p.transport.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Scheme != "https" {
			t.Error("registry request or credentials were sent over HTTP")
		}
		return nil, errors.New("private-tls-error")
	})
	_, err := p.resolveImage(t.Context(), "10.1.2.3:5000/team/runner:lts")
	if err == nil || requests != 1 || strings.Contains(err.Error(), "private-") {
		t.Fatalf("registry downgrade: err=%v requests=%d", err, requests)
	}
}

func TestRegistryChecksIgnoreDockerCredentials(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("DOCKER_CONFIG", directory)
	t.Setenv("PATH", directory+":/usr/bin:/bin")
	config := `{"auths":{"registry.example.test":{"username":"fixture","password":"private-password"}},"credsStore":"fixture"}`
	if err := os.WriteFile(filepath.Join(directory, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	helper := "#!/bin/sh\nprintf called > \"$DOCKER_CONFIG/helper-called\"\nexit 99\n"
	if err := os.WriteFile(filepath.Join(directory, "docker-credential-fixture"), []byte(helper), 0700); err != nil {
		t.Fatal(err)
	}
	p := rpcServer(t, func(http.ResponseWriter, rpcRequest) { t.Error("unexpected MCP call") })
	registryFixture(t, p, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("registry check sent configured Docker credentials")
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	_, err := p.resolveImage(t.Context(), "registry.example.test/team/runner:lts")
	var failure *provider.Error
	if !errors.As(err, &failure) || failure.Diagnostic == nil || failure.Diagnostic.HTTPStatus != 401 || failure.Diagnostic.Code != "RunnerImageRefreshFailed" {
		t.Fatal("private image check lost its 401 refresh failure")
	}
	if _, err := os.Stat(filepath.Join(directory, "helper-called")); !os.IsNotExist(err) {
		t.Fatal("registry check ran a credential helper")
	}
}

func TestAnonymousRegistryTokenFailuresStayRedacted(t *testing.T) {
	for _, test := range []struct {
		name, realm string
		status      int
		wantTokens  int
	}{
		{"token denied", "https://registry.example.test/token", 403, 1},
		{"insecure token endpoint", "http://registry.example.test/token", 401, 0},
		{"userinfo in token endpoint", "https://fixture:private-password@registry.example.test/token", 0, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := rpcServer(t, func(http.ResponseWriter, rpcRequest) { t.Error("unexpected MCP call") })
			tokens := 0
			registryFixture(t, p, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/token" {
					tokens++
					w.WriteHeader(test.status)
					if _, err := fmt.Fprint(w, `{"errors":[{"code":"DENIED","message":"private-response"}]}`); err != nil {
						t.Error(err)
					}
					return
				}
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="registry.example.test"`, test.realm))
				w.WriteHeader(http.StatusUnauthorized)
			})
			_, err := p.resolveImage(t.Context(), "registry.example.test/team/runner:lts")
			var failure *provider.Error
			if !errors.As(err, &failure) || failure.Diagnostic == nil || failure.Diagnostic.HTTPStatus != test.status || failure.Diagnostic.Code != "RunnerImageRefreshFailed" || tokens != test.wantTokens || strings.Contains(err.Error(), "private-") {
				t.Fatalf("anonymous token failure lost its diagnostic or redaction: err=%v tokens=%d", err, tokens)
			}
		})
	}
}

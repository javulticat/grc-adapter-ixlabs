package ixlabs

import (
	"context"
	_ "crypto/sha512"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
)

func (p *Provider) resolveImage(ctx context.Context, image string) (string, error) {
	failure := diagnosticError(provider.Transient, "runner image registry digest check failed; cached startup is allowed when the image is available", provider.Diagnostic{Operation: "registry_head", Code: "RunnerImageRefreshFailed"})
	ref, err := reference.ParseDockerRef(image)
	if err != nil {
		return "", failure
	}
	if pinned, ok := ref.(reference.Digested); ok {
		return reference.TrimNamed(ref).Name() + "@" + pinned.Digest().String(), nil
	}
	host, repository := reference.Domain(ref), reference.Path(ref)
	if host == "docker.io" {
		host = "registry-1.docker.io"
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ctx = auth.AppendScopesForHost(ctx, host, auth.ScopeRepository(repository, auth.ActionPull))
	endpoint := url.URL{Scheme: "https", Host: host, Path: "/v2/" + repository + "/manifests/" + ref.(reference.NamedTagged).Tag()}
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint.String(), nil)
	if err != nil {
		return "", failure
	}
	request.Header.Set("Accept", "application/vnd.oci.image.index.v1+json,application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.list.v2+json,application/vnd.docker.distribution.manifest.v2+json")
	// A nil Credential function keeps token exchanges anonymous without reading Docker settings.
	client := &auth.Client{Client: &http.Client{Transport: registryHTTP{RoundTripper: p.transport.http.Transport, status: &failure.Diagnostic.HTTPStatus}}}
	response, err := client.Do(request)
	if err != nil {
		return "", failure
	}
	defer response.Body.Close()
	failure.Diagnostic.HTTPStatus = response.StatusCode
	if response.StatusCode != http.StatusOK {
		return "", failure
	}
	resolved, err := digest.Parse(response.Header.Get("Docker-Content-Digest"))
	if err != nil {
		return "", failure
	}
	return reference.TrimNamed(ref).Name() + "@" + resolved.String(), nil
}

type registryHTTP struct {
	http.RoundTripper
	status *int
}

func (t registryHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	*t.status = 0
	if r.URL.Scheme != "https" || r.URL.User != nil || (strings.Contains(r.URL.Path, "/manifests/") && r.Method != http.MethodHead) {
		return nil, errors.New("registry checks require HTTPS and manifest HEAD requests")
	}
	response, err := t.RoundTripper.RoundTrip(r)
	if response != nil {
		*t.status = response.StatusCode
	}
	return response, err
}

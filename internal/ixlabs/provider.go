// Package ixlabs hosts runners through the iximiuz Labs MCP API.
package ixlabs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
)

const defaultEndpoint = "https://labs.iximiuz.com/mcp"

const ownershipPath = "/opt/gitlab-runner-controller/ownership.json"

type PoolOptions struct {
	Playground    string `json:"playground"`
	Machine       string `json:"machine"`
	Prebuilt      bool   `json:"prebuilt"`
	ImagePullTask string `json:"image_pull_task"`
}

type Provider struct {
	transport   *transport
	description provider.Description
	verified    bool
}

func diagnosticError(kind provider.ErrorKind, detail string, diagnostic provider.Diagnostic) *provider.Error {
	return &provider.Error{Operation: diagnostic.Operation, Kind: kind, Detail: detail, Diagnostic: &diagnostic}
}

func invalid(operation, code, detail string) *provider.Error {
	err := diagnosticError(provider.Invalid, detail, provider.Diagnostic{Operation: operation, Code: code})
	err.NoSideEffect = true
	return err
}

// Result errors follow a successful MCP call, which requires HTTP 200.
func toolResultError(tool, code, detail string) *provider.Error {
	return diagnosticError(provider.Transient, detail, provider.Diagnostic{Operation: tool, HTTPStatus: http.StatusOK, Code: code})
}

func toolExitError(tool, stage string, exitCode int, detail string) *provider.Error {
	return toolResultError(tool, stage+"_Exit"+strconv.Itoa(exitCode), detail)
}

// New reads only the adapter's allowlisted child environment.
func New(getenv func(string) string, timeout time.Duration) (*Provider, error) {
	endpoint := getenv("ADAPTER_ENDPOINT")
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(endpoint, "\r\n\x00") {
		return nil, invalid("configuration", "InvalidEndpoint", "endpoint must be an HTTPS URL without credentials, query, or fragment")
	}
	u.Host = strings.ToLower(u.Host)
	if u.Port() == "443" {
		u.Host = strings.ToLower(u.Hostname())
		if strings.Contains(u.Host, ":") {
			u.Host = "[" + u.Host + "]"
		}
	}
	if u.Port() != "" {
		if port, err := strconv.Atoi(u.Port()); err != nil || port < 1 || port > 65535 {
			return nil, invalid("configuration", "InvalidEndpointPort", "endpoint port is invalid")
		}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if u.RawPath != "" {
		u.RawPath = strings.TrimRight(u.RawPath, "/")
	}
	endpoint = u.String()
	token := getenv("ADAPTER_TOKEN")
	if !singleLine(token) {
		return nil, invalid("configuration", "InvalidCredential", "ADAPTER_TOKEN must contain a nonempty single-line secret")
	}
	identity := getenv("ADAPTER_ACCOUNT_ID")
	service, id, ok := strings.Cut(identity, ":")
	if !ok || !singleLine(id) || len(identity) > 256 || strings.Contains(id, ":") || strings.TrimSpace(id) != id || (service != "github" && service != "gitlab" && service != "google") {
		return nil, invalid("configuration", "InvalidAccountIdentity", "ADAPTER_ACCOUNT_ID must select a linked profile ID")
	}
	lifecycle := provider.Lifecycle(getenv("ADAPTER_LIFECYCLE"))
	if lifecycle != provider.Retained && lifecycle != provider.Disposable {
		return nil, invalid("configuration", "InvalidLifecycle", "ADAPTER_LIFECYCLE must be retained or disposable")
	}
	protocol := getenv("ADAPTER_PROTOCOL_VERSION")
	if protocol == "" {
		protocol = "2025-11-25"
	}
	if !singleLine(protocol) {
		return nil, invalid("configuration", "InvalidProtocolVersion", "invalid MCP protocol version")
	}
	revision, err := adapterRevision()
	if err != nil {
		return nil, invalid("configuration", "InvalidBuildRevision", err.Error())
	}
	digest := sha256.Sum256([]byte(endpoint))
	return &Provider{transport: &transport{endpoint: endpoint, token: token, protocol: protocol, http: newHTTPClient(timeout)}, description: provider.Description{
		Identity: identity, Scope: "ixlabs:" + hex.EncodeToString(digest[:]), Lifecycle: lifecycle, Revision: revision, AbsenceConfirmsDestroy: lifecycle == provider.Disposable,
	}}, nil
}

func singleLine(value string) bool {
	return strings.TrimSpace(value) != "" && !strings.ContainsAny(value, "\r\n\x00")
}

func (p *Provider) Describe(ctx context.Context) (provider.Description, error) {
	p.verified = false
	var profile struct {
		GitHub string `json:"githubProfileId"`
		GitLab string `json:"gitlabProfileId"`
		Google string `json:"googleProfileId"`
	}
	if err := p.transport.call(ctx, "get_my_profile", struct{}{}, &profile); err != nil {
		return provider.Description{}, err
	}
	canonical := ""
	for _, linked := range []struct{ namespace, id string }{{"github", profile.GitHub}, {"gitlab", profile.GitLab}, {"google", profile.Google}} {
		if linked.id != "" {
			canonical = linked.namespace + ":" + linked.id
			break
		}
	}
	if canonical == "" || canonical != p.description.Identity {
		err := invalid("get_my_profile", "AccountIdentityMismatch", "canonical account identity is missing or differs from configuration")
		err.Diagnostic.HTTPStatus = http.StatusOK
		return provider.Description{}, err
	}
	p.verified = true
	return p.description, nil
}

func (p *Provider) mutation(operation string, lifecycle provider.Lifecycle) error {
	if p.description.Lifecycle != lifecycle {
		return invalid(operation, "LifecycleMismatch", "operation is incompatible with the configured lifecycle")
	}
	if !p.verified {
		return invalid(operation, "AccountUnverified", "account identity has not been verified")
	}
	return nil
}

func poolOptions(raw json.RawMessage) (PoolOptions, error) {
	options := PoolOptions{Playground: "docker", Machine: "docker-01"}
	if len(raw) > 0 {
		if err := decodeStrict(raw, &options); err != nil {
			return options, invalid("options", "InvalidComputeOptions", "invalid compute options")
		}
	}
	if !singleLine(options.Playground) || !singleLine(options.Machine) {
		return options, invalid("options", "InvalidPlacement", "playground and machine must be nonempty single-line values")
	}
	if options.ImagePullTask == "" && !options.Prebuilt {
		options.ImagePullTask = "init_pull_runner_image"
	}
	if options.ImagePullTask != "" && !singleLine(options.ImagePullTask) {
		return options, invalid("options", "InvalidImagePullTask", "invalid image pull task name")
	}
	return options, nil
}

func (*Provider) ValidateOptions(raw json.RawMessage) error { _, err := poolOptions(raw); return err }

type play struct {
	ID        string    `json:"id"`
	Running   *bool     `json:"running"`
	CreatedAt time.Time `json:"createdAt"`
}

func (p play) resource() (provider.Resource, error) {
	if !singleLine(p.ID) || p.Running == nil {
		return provider.Resource{}, errors.New("resource ID or power state is missing")
	}
	status := provider.Stopped
	if *p.Running {
		status = provider.Running
	}
	return provider.Resource{ID: p.ID, State: status, CreatedAt: p.CreatedAt}, nil
}

func (p *Provider) List(ctx context.Context) ([]provider.Resource, error) {
	var raw json.RawMessage
	if err := p.transport.call(ctx, "list_plays", map[string]any{"all": false}, &raw); err != nil {
		return nil, err
	}
	var result struct {
		Plays json.RawMessage `json:"plays"`
	}
	if err := decodeStrict(raw, &result); err != nil {
		return nil, toolResultError("list_plays", "InvalidInventory", "resource inventory is missing or has unsupported completeness metadata")
	}
	var plays []play
	if err := json.Unmarshal(result.Plays, &plays); err != nil || plays == nil {
		return nil, toolResultError("list_plays", "InvalidInventory", "resource inventory is missing or invalid")
	}
	resources := make([]provider.Resource, 0, len(plays))
	seen := map[string]bool{}
	for _, item := range plays {
		resource, err := item.resource()
		if err != nil {
			return nil, toolResultError("list_plays", "InvalidResource", err.Error())
		}
		if seen[resource.ID] {
			return nil, toolResultError("list_plays", "DuplicateResourceID", "duplicate resource IDs in inventory")
		}
		seen[resource.ID] = true
		resources = append(resources, resource)
	}
	return resources, nil
}

func (p *Provider) Create(ctx context.Context, request provider.CreateRequest) (provider.Resource, error) {
	if err := p.mutation("start_play", p.description.Lifecycle); err != nil {
		return provider.Resource{}, err
	}
	if !singleLine(request.OperationID) || len(request.OperationID) > 256 || strings.TrimSpace(request.OperationID) != request.OperationID || strings.ContainsFunc(request.OperationID, unicode.IsControl) {
		return provider.Resource{}, invalid("start_play", "InvalidOperationID", "creation operation ID must be a nonempty single-line identifier of at most 256 bytes")
	}
	options, err := poolOptions(request.Options)
	if err != nil {
		return provider.Resource{}, err
	}
	runtime, err := runtimeOptions(request.Runner.Options)
	if err != nil {
		return provider.Resource{}, err
	}
	if err := validateRunner(request.Runner); err != nil {
		return provider.Resource{}, err
	}
	marker, err := json.Marshal(struct {
		Version         int    `json:"version"`
		OperationID     string `json:"operation_id"`
		RunnerName      string `json:"runner_name"`
		AccountIdentity string `json:"account_identity"`
		EndpointScope   string `json:"endpoint_scope"`
		AdapterRevision string `json:"adapter_revision"`
	}{1, request.OperationID, request.Runner.Name, p.description.Identity, p.description.Scope, p.description.Revision})
	if err != nil {
		return provider.Resource{}, invalid("start_play", "OwnershipEncodingFailed", "could not encode creation ownership marker")
	}
	args := map[string]any{
		"playground":   options.Playground,
		"startupFiles": []map[string]any{{"path": ownershipPath, "content": string(marker), "owner": "root", "mode": "600", "machines": []string{options.Machine}}},
	}
	if !options.Prebuilt {
		args["initTasks"] = map[string]any{options.ImagePullTask: map[string]any{"init": true, "machine": options.Machine, "user": "root", "timeout_seconds": 240, "run": "docker pull " + quote(runtime.Image)}}
	}
	var result play
	if err := p.transport.call(ctx, "start_play", args, &result); err != nil {
		return provider.Resource{}, err
	}
	resource, err := result.resource()
	if err != nil {
		err := toolResultError("start_play", "InvalidResource", "creation response omitted identity or state")
		err.Kind = provider.Uncertain
		return provider.Resource{}, err
	}
	return resource, nil
}

func (p *Provider) Resume(ctx context.Context, id string) error {
	if err := p.mutation("restart_play", provider.Retained); err != nil {
		return err
	}
	var result play
	if err := p.transport.call(ctx, "restart_play", map[string]any{"playId": id}, &result); err != nil {
		return err
	}
	if result.ID != id {
		return toolResultError("restart_play", "ResourceIDMismatch", "restart returned an unexpected resource ID")
	}
	return nil
}

func (p *Provider) confirmed(ctx context.Context, tool, id string, confirm bool) error {
	var result struct {
		OK bool   `json:"ok"`
		ID string `json:"playId"`
	}
	args := map[string]any{"playId": id}
	if confirm {
		args["confirm"] = true
	}
	if err := p.transport.call(ctx, tool, args, &result); err != nil {
		return err
	}
	if !result.OK || result.ID != id {
		return toolResultError(tool, "LifecycleUnconfirmed", "lifecycle operation did not confirm the requested resource")
	}
	return nil
}

func (p *Provider) Persist(ctx context.Context, id string) error {
	if err := p.mutation("persist_play", provider.Retained); err != nil {
		return err
	}
	return p.confirmed(ctx, "persist_play", id, false)
}
func (p *Provider) Stop(ctx context.Context, id string) error {
	if err := p.mutation("stop_play", provider.Retained); err != nil {
		return err
	}
	return p.confirmed(ctx, "stop_play", id, false)
}
func (p *Provider) Destroy(ctx context.Context, id string) error {
	if err := p.mutation("destroy_play", provider.Disposable); err != nil {
		return err
	}
	return p.confirmed(ctx, "destroy_play", id, true)
}

func (p *Provider) write(ctx context.Context, id, machine, path, content, mode string) error {
	if len(content) > 46080 {
		return invalid("write_file", "FileTooLarge", "file content exceeds service limit")
	}
	var result struct {
		OK bool `json:"ok"`
	}
	if err := p.transport.call(ctx, "write_file", map[string]any{"playId": id, "machine": machine, "path": path, "content": content, "user": "root", "mode": mode}, &result); err != nil {
		return err
	}
	if !result.OK {
		return toolResultError("write_file", "WriteUnconfirmed", "file write was not confirmed")
	}
	return nil
}

func (p *Provider) command(ctx context.Context, id, machine, command string) (int, error) {
	var result struct {
		ExitCode *int `json:"exitCode"`
		TimedOut bool `json:"timedOut"`
	}
	if err := p.transport.call(ctx, "run_shell_command", map[string]any{"playId": id, "machine": machine, "user": "root", "cmd": command, "timeoutSeconds": 45}, &result); err != nil {
		return -1, err
	}
	if result.TimedOut {
		return -1, toolResultError("run_shell_command", "CommandTimedOut", "runner command timed out")
	}
	if result.ExitCode == nil {
		return -1, toolResultError("run_shell_command", "ExitStatusMissing", "runner command omitted exit status")
	}
	return *result.ExitCode, nil
}

var _ provider.Provider = (*Provider)(nil)

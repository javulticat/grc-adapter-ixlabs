package ixlabs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/javulticat/gitlab-runner-controller/pkg/provider"
)

type transport struct {
	endpoint string
	token    string
	protocol string
	http     *http.Client
	sequence atomic.Uint64
}

type envelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      uint64          `json:"id"`
	Error   json.RawMessage `json:"error"`
	Result  *struct {
		Structured json.RawMessage `json:"structuredContent"`
		IsError    bool            `json:"isError"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
}

func (t *transport) call(ctx context.Context, tool string, arguments any, result any) error {
	diagnostic := provider.Diagnostic{Operation: tool}
	failure := func(kind provider.ErrorKind, detail string) *provider.Error {
		return diagnosticError(kind, detail, diagnostic)
	}
	id := t.sequence.Add(1)
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": arguments}})
	if err != nil {
		return failure(provider.Invalid, "invalid arguments")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(data))
	if err != nil {
		return failure(provider.Invalid, "invalid endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+t.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", t.protocol)
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", tool)
	kind := provider.Transient
	if tool == "start_play" || tool == "destroy_play" {
		kind = provider.Uncertain
	}
	response, err := t.http.Do(req)
	if err != nil {
		return failure(kind, "request failed or timed out")
	}
	defer response.Body.Close()
	diagnostic.HTTPStatus = response.StatusCode
	if response.StatusCode != http.StatusOK {
		diagnostic.Code = cloudflareCode(response)
		if response.StatusCode >= 400 && response.StatusCode < 500 {
			kind = provider.Invalid
		}
		if response.StatusCode == http.StatusTooManyRequests {
			delay := retryDelay(response.Header, time.Now())
			if delay == 0 {
				delay = 30 * time.Second
			}
			err := failure(provider.Transient, "rate limit reached")
			err.RetryAfter, err.NoSideEffect = delay, true
			return err
		}
		switch response.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
			err := failure(kind, fmt.Sprintf("HTTP %d", response.StatusCode))
			err.NoSideEffect = true
			return err
		}
		return failure(kind, fmt.Sprintf("HTTP %d", response.StatusCode))
	}
	body, err := readBody(response, 4<<20)
	if err != nil {
		return failure(kind, err.Error())
	}
	if strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		body, err = sseResponse(body, id)
		if err != nil {
			return failure(kind, err.Error())
		}
	}
	var message envelope
	if err := json.Unmarshal(body, &message); err != nil || message.JSONRPC != "2.0" || message.ID != id {
		return failure(kind, "invalid JSON-RPC response or request ID")
	}
	if len(message.Error) > 0 && string(message.Error) != "null" {
		var rpcError struct {
			Code *int64 `json:"code"`
		}
		if json.Unmarshal(message.Error, &rpcError) == nil && rpcError.Code != nil && message.Result == nil {
			diagnostic.Code = fmt.Sprintf("JSONRPC_%d", *rpcError.Code)
			switch *rpcError.Code {
			case -32600, -32601, -32602:
				err := failure(provider.Invalid, "JSON-RPC request rejected before dispatch")
				err.NoSideEffect = true
				return err
			}
		}
		return failure(kind, "JSON-RPC error (response detail suppressed)")
	}
	if message.Result == nil {
		return failure(kind, "missing tool result")
	}
	if message.Result.IsError {
		return failure(kind, "tool failed (response detail suppressed)")
	}
	if raw := message.Result.Structured; len(raw) > 0 && string(raw) != "null" {
		if json.Unmarshal(raw, result) != nil {
			return failure(kind, "invalid structured tool result")
		}
		return nil
	}
	for _, content := range message.Result.Content {
		if content.Type == "text" && json.Unmarshal([]byte(content.Text), result) == nil {
			return nil
		}
	}
	return failure(kind, "missing JSON tool content")
}

func cloudflareCode(response *http.Response) string {
	if response.StatusCode != http.StatusForbidden {
		return ""
	}
	if response.Header.Get("Cf-Mitigated") == "challenge" {
		return "CloudflareChallenge"
	}
	if !strings.EqualFold(strings.TrimSpace(response.Header.Get("Server")), "cloudflare") && response.Header.Get("Cf-Ray") == "" {
		return ""
	}
	body, err := readBody(response, 32<<10)
	if err != nil {
		// Optional page detection must not change the HTTP failure classification.
		return ""
	}
	page := string(body)
	if strings.Contains(page, "Sorry, you have been blocked") && strings.Contains(page, "Cloudflare Ray ID") {
		return "CloudflareFirewallBlock"
	}
	if strings.Contains(page, `cf-error-code">1020<`) && strings.Contains(page, "Access denied") && strings.Contains(page, "Cloudflare") {
		return "Cloudflare1020"
	}
	return ""
}

func sseResponse(body []byte, id uint64) ([]byte, error) {
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 4096), 4<<20)
	var lines []string
	var found []byte
	consume := func() error {
		if len(lines) == 0 {
			return nil
		}
		data := []byte(strings.Join(lines, "\n"))
		lines = nil
		var event struct {
			ID uint64 `json:"id"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return errors.New("invalid SSE JSON")
		}
		if event.ID == id {
			if found != nil {
				return errors.New("duplicate SSE response")
			}
			found = data
		}
		return nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := consume(); err != nil {
				return nil, err
			}
		} else if strings.HasPrefix(line, "data:") {
			lines = append(lines, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if scanner.Err() != nil {
		return nil, errors.New("SSE event exceeds size limit")
	}
	if err := consume(); err != nil {
		return nil, err
	}
	if found == nil {
		return nil, errors.New("SSE response ID not found")
	}
	return found, nil
}

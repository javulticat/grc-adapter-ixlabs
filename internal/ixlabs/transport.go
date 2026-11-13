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
	id := t.sequence.Add(1)
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": arguments}})
	if err != nil {
		return &provider.Error{Operation: tool, Kind: provider.Invalid, Detail: "invalid arguments"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(data))
	if err != nil {
		return &provider.Error{Operation: tool, Kind: provider.Invalid, Detail: "invalid endpoint"}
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
	failure := func(detail string) error { return &provider.Error{Operation: tool, Kind: kind, Detail: detail} }
	response, err := t.http.Do(req)
	if err != nil {
		return failure("request failed or timed out")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		if response.StatusCode >= 400 && response.StatusCode < 500 {
			kind = provider.Invalid
		}
		if response.StatusCode == http.StatusTooManyRequests {
			delay := retryDelay(response.Header, time.Now())
			if delay == 0 {
				delay = 30 * time.Second
			}
			return &provider.Error{Operation: tool, Kind: provider.Transient, Detail: "rate limit reached", RetryAfter: delay, NoSideEffect: true}
		}
		switch response.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
			return &provider.Error{Operation: tool, Kind: kind, Detail: fmt.Sprintf("HTTP %d", response.StatusCode), NoSideEffect: true}
		}
		return failure(fmt.Sprintf("HTTP %d", response.StatusCode))
	}
	body, err := readBody(response, 4<<20)
	if err != nil {
		return failure(err.Error())
	}
	if strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		body, err = sseResponse(body, id)
		if err != nil {
			return failure(err.Error())
		}
	}
	var message envelope
	if err := json.Unmarshal(body, &message); err != nil || message.JSONRPC != "2.0" || message.ID != id {
		return failure("invalid JSON-RPC response or request ID")
	}
	if len(message.Error) > 0 && string(message.Error) != "null" {
		var rpcError struct {
			Code int `json:"code"`
		}
		if json.Unmarshal(message.Error, &rpcError) == nil && message.Result == nil {
			switch rpcError.Code {
			case -32600, -32601, -32602:
				return &provider.Error{Operation: tool, Kind: provider.Invalid, Detail: "JSON-RPC request rejected before dispatch", NoSideEffect: true}
			}
		}
		return failure("JSON-RPC error (response detail suppressed)")
	}
	if message.Result == nil {
		return failure("missing tool result")
	}
	if message.Result.IsError {
		return failure("tool failed (response detail suppressed)")
	}
	if raw := message.Result.Structured; len(raw) > 0 && string(raw) != "null" {
		if json.Unmarshal(raw, result) != nil {
			return failure("invalid structured tool result")
		}
		return nil
	}
	for _, content := range message.Result.Content {
		if content.Type == "text" && json.Unmarshal([]byte(content.Text), result) == nil {
			return nil
		}
	}
	return failure("missing JSON tool content")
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

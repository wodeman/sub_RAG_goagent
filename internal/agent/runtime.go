package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var ErrRuntimeNotFound = errors.New("runtime resource not found")

type Command struct {
	ID             string          `json:"commandId"`
	Type           string          `json:"type"`
	RunID          string          `json:"runId"`
	ConversationID string          `json:"conversationId"`
	IssuedAt       string          `json:"issuedAt"`
	Payload        json.RawMessage `json:"payload"`
}

type Decision struct {
	ID      string  `json:"commandId"`
	RunID   string  `json:"runId"`
	Status  string  `json:"status"`
	Reason  *string `json:"reasonCode"`
	Message *string `json:"message"`
}

type RuntimeState struct {
	RunID          string `json:"integrationRunId"`
	ConversationID string `json:"conversationId"`
}

type CommandState struct {
	ID       string  `json:"commandId"`
	RunID    string  `json:"integrationRunId"`
	Decision string  `json:"decision"`
	Status   string  `json:"status"`
	Effect   string  `json:"effect"`
	Reason   *string `json:"reasonCode"`
}

type Message struct {
	ID        string `json:"id"`
	Sequence  int64  `json:"sequence"`
	Role      string `json:"role"`
	Content   string `json:"content"`
	CreatedAt string `json:"createdAt"`
}

type PermissionDecision struct {
	ResponseID string `json:"responseId"`
	Decision   string `json:"decision"`
}

type Runtime struct {
	base, token string
	client      *http.Client
	timeout     time.Duration
}

func NewRuntime(base, token string, timeout time.Duration) *Runtime {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	transport.ResponseHeaderTimeout = timeout
	return &Runtime{
		base: strings.TrimRight(base, "/"), token: token, timeout: timeout,
		client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

func (c *Runtime) request(ctx context.Context, method, path, accept string, input any) (*http.Response, error) {
	if c.base == "" || c.token == "" {
		return nil, errors.New("runtime URL and integration token are required")
	}
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/internal/v1/runtime"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", accept)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrRuntimeNotFound
	}
	return nil, fmt.Errorf("runtime returned HTTP %d", resp.StatusCode)
}

func (c *Runtime) exchange(ctx context.Context, method, path string, input, output any) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	resp, err := c.request(ctx, method, path, "application/json", input)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(output)
}

func (c *Runtime) Send(ctx context.Context, cmd Command) (Decision, error) {
	var result Decision
	err := c.exchange(ctx, http.MethodPost, "/commands", cmd, &result)
	if err == nil && (result.ID != cmd.ID || result.RunID != cmd.RunID ||
		(result.Status != "ACCEPTED" && result.Status != "REJECTED")) {
		err = errors.New("invalid runtime command decision")
	}
	return result, err
}

func runPath(id string) string { return "/runs/" + url.PathEscape(id) }

func (c *Runtime) State(ctx context.Context, id string) (RuntimeState, error) {
	var state RuntimeState
	err := c.exchange(ctx, http.MethodGet, runPath(id)+"/state", nil, &state)
	return state, err
}

func (c *Runtime) Reconcile(ctx context.Context, id string) (CommandState, error) {
	var state CommandState
	err := c.exchange(ctx, http.MethodPost, "/commands/"+url.PathEscape(id)+"/reconcile", nil, &state)
	return state, err
}

func (c *Runtime) CommandState(ctx context.Context, id string) (CommandState, error) {
	var state CommandState
	err := c.exchange(ctx, http.MethodGet, "/commands/"+url.PathEscape(id), nil, &state)
	return state, err
}

func (c *Runtime) Lifecycle(ctx context.Context, id string, after int64) ([]LifecycleEvent, error) {
	var result struct {
		RunID  string           `json:"integrationRunId"`
		Events []LifecycleEvent `json:"events"`
	}
	err := c.exchange(ctx, http.MethodGet, runPath(id)+"/lifecycle-events?afterSequence="+strconv.FormatInt(after, 10), nil, &result)
	if err == nil && result.RunID != id {
		err = errors.New("invalid runtime lifecycle response identity")
	}
	return result.Events, err
}

func (c *Runtime) Messages(ctx context.Context, id string) ([]Message, error) {
	result := struct {
		RunID    string    `json:"integrationRunId"`
		Messages []Message `json:"messages"`
	}{Messages: []Message{}}
	err := c.exchange(ctx, http.MethodGet, runPath(id)+"/messages", nil, &result)
	if errors.Is(err, ErrRuntimeNotFound) {
		return []Message{}, nil
	}
	if err == nil && result.RunID != id {
		err = errors.New("invalid runtime messages response identity")
	}
	if result.Messages == nil {
		result.Messages = []Message{}
	}
	for i := range result.Messages {
		result.Messages[i].ID = "transcript-" + strconv.FormatInt(result.Messages[i].Sequence, 10)
	}
	return result.Messages, err
}

func (c *Runtime) Permission(ctx context.Context, runID, requestID string, decision PermissionDecision) (bool, error) {
	var result struct {
		RunID    string `json:"runId"`
		Accepted bool   `json:"accepted"`
	}
	err := c.exchange(ctx, http.MethodPost, runPath(runID)+"/permissions/"+url.PathEscape(requestID), decision, &result)
	if err == nil && result.Accepted && result.RunID != runID {
		err = errors.New("invalid runtime permission response identity")
	}
	return result.Accepted, err
}

func (c *Runtime) Events(ctx context.Context, id string) (io.ReadCloser, error) {
	response, err := c.request(ctx, http.MethodGet, runPath(id)+"/events", "text/event-stream", nil)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		response.Body.Close()
		return nil, errors.New("runtime did not return an event stream")
	}
	return response.Body, nil
}

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
)

type CapabilityRequest struct {
	Protocol string          `json:"protocolVersion"`
	RunID    string          `json:"runId"`
	CallID   string          `json:"callId"`
	Name     string          `json:"capability"`
	Args     json.RawMessage `json:"arguments"`
}

type CapabilityError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Denied  bool   `json:"-"`
}

func (e CapabilityError) Error() string { return e.Code + ": " + e.Message }

type CapabilityResult struct {
	Protocol string           `json:"protocolVersion"`
	RunID    string           `json:"runId"`
	CallID   string           `json:"callId"`
	Status   string           `json:"status"`
	Data     any              `json:"data,omitempty"`
	Error    *CapabilityError `json:"error,omitempty"`
}

type Tool func(context.Context, Run, CapabilityRequest) (any, error)

func (s Store) Invoke(ctx context.Context, request CapabilityRequest, tools map[string]Tool) CapabilityResult {
	result := CapabilityResult{Protocol: "v1", RunID: request.RunID, CallID: request.CallID, Status: "FAILED"}
	data, err := s.invoke(ctx, request, tools)
	if err == nil {
		result.Status = "SUCCEEDED"
		result.Data = data
		return result
	}
	var problem CapabilityError
	if !errors.As(err, &problem) {
		slog.Error("capability request failed", "runId", request.RunID, "callId", request.CallID, "error", err)
		problem = CapabilityError{Code: "CAPABILITY_FAILED", Message: "Workspace could not complete the capability"}
	}
	if problem.Denied {
		result.Status = "DENIED"
	}
	result.Error = &problem
	return result
}

func (s Store) invoke(ctx context.Context, request CapabilityRequest, tools map[string]Tool) (any, error) {
	if request.Protocol != "v1" || !validText(request.RunID, 64) || !validText(request.CallID, 128) || !validText(request.Name, 128) {
		return nil, CapabilityError{Code: "INVALID_REQUEST", Message: "v1 and valid runId, callId and capability are required", Denied: true}
	}
	run, err := s.Run(ctx, request.RunID)
	if errors.Is(err, ErrNotFound) {
		return nil, CapabilityError{Code: "RUN_NOT_FOUND", Message: "AgentRun not found", Denied: true}
	}
	if err != nil {
		return nil, err
	}
	if run.Status != Running {
		return nil, CapabilityError{Code: "RUN_NOT_ACTIVE", Message: "AgentRun is not running", Denied: true}
	}
	var allowed []string
	if json.Unmarshal(run.AllowedTools, &allowed) != nil || !slices.Contains(allowed, request.Name) {
		return nil, CapabilityError{Code: "CAPABILITY_NOT_ALLOWED", Message: "Capability is outside the run tool scope", Denied: true}
	}
	tool, ok := tools[request.Name]
	if !ok {
		return nil, CapabilityError{Code: "UNKNOWN_CAPABILITY", Message: "Unknown capability"}
	}
	if len(request.Args) == 0 {
		request.Args = json.RawMessage("{}")
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(request.Args, &object) != nil || object == nil {
		return nil, CapabilityError{Code: "INVALID_REQUEST", Message: "arguments must be an object"}
	}
	return tool(ctx, run, request)
}

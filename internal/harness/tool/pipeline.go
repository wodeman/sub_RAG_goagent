package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

const (
	DefaultMaxWorkers     = 8
	DefaultMaxResultBytes = 16 << 10
	DefaultTimeout        = 30 * time.Second
)

type ResultStore interface {
	PutResult(context.Context, string, []byte) error
}

type Record func(context.Context, string, string, any) error

type Call struct {
	Key        string
	ProviderID string
	Request    agent.CapabilityRequest
}

func NewCall(runID, turn string, index int, call provider.Call) Call {
	key := fmt.Sprintf("%s:tool:%d", turn, index)
	return Call{Key: key, ProviderID: call.ID, Request: agent.CapabilityRequest{
		Protocol: "v1", RunID: runID, CallID: uuid.NewSHA1(uuid.NameSpaceOID, []byte(runID+":"+key)).String(),
		Name: call.Function.Name, Args: json.RawMessage(call.Function.Arguments),
	}}
}

func (c Call) PermissionID() string { return "permission_" + c.Request.CallID }

func (c Call) ReadOnly() bool {
	switch c.Request.Name {
	case "search_workspace", "list_folder", "get_document":
		return true
	default:
		return false
	}
}

func (c Call) CacheKey() string {
	if !c.ReadOnly() || !json.Valid(c.Request.Args) {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(c.Request.Args))
	decoder.UseNumber()
	var args map[string]any
	if decoder.Decode(&args) != nil || args == nil {
		return ""
	}
	raw, _ := json.Marshal(args)
	return c.Request.Name + ":" + string(raw)
}

type Result struct {
	Message provider.Message
	CallID  string
	// Cacheable identifies an observed result rather than a recovery placeholder.
	Cacheable bool
}

type Pipeline struct {
	MaxWorkers, MaxResultBytes int
	Timeout                    time.Duration
	Objects                    ResultStore
	Record                     Record
	Approve                    func(context.Context, agent.PermissionRequest) (bool, error)
	Invoke                     func(context.Context, agent.CapabilityRequest) agent.CapabilityResult
	Allowed                    func(string) bool
	MutationReceipt            func(context.Context, agent.CapabilityRequest) (agent.CapabilityResult, bool, error)
}

func (p Pipeline) Dispatch(ctx, durable context.Context, calls []Call, cached map[string]Result) ([]provider.Message, error) {
	var messages []provider.Message
	for first := 0; first < len(calls); {
		last := first + 1
		if calls[first].ReadOnly() {
			for last < len(calls) && calls[last].ReadOnly() {
				last++
			}
		}
		batch, err := p.partition(ctx, durable, calls[first:last], cached)
		if err != nil {
			return nil, err
		}
		messages = append(messages, batch...)
		first = last
	}
	return messages, nil
}

func (p Pipeline) partition(ctx, durable context.Context, calls []Call, cached map[string]Result) ([]provider.Message, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	group, work := errgroup.WithContext(ctx)
	workers := p.MaxWorkers
	if workers <= 0 {
		workers = DefaultMaxWorkers
	}
	group.SetLimit(workers)
	results := make([]Result, len(calls))
	duplicates := make(map[string]int)
	sources := make([]int, len(calls))
	for i := range sources {
		sources[i] = i
	}
	var prepareErr error
	for i, call := range calls {
		key := call.CacheKey()
		if result, ok := cached[key]; key != "" && ok {
			results[i] = result
			continue
		}
		if first, ok := duplicates[key]; key != "" && ok {
			sources[i] = first
			continue
		}
		if key != "" {
			duplicates[key] = i
		}
		prepared, err := p.prepare(work, call)
		if err != nil {
			prepareErr = err
			cancel()
			break
		}
		group.Go(func() (err error) {
			defer func() {
				if recover() != nil {
					err = errors.New("tool worker panicked")
				}
			}()
			if err := work.Err(); err != nil {
				return err
			}
			results[i], err = p.invoke(work, durable, call, prepared)
			if err != nil {
				return err
			}
			return p.Record(durable, call.Key+":stored", "tool_result", results[i])
		})
	}
	// Persist available results even when a sibling was interrupted. Replay fills
	// missing slots before any of these messages reach the next model request.
	workErr := group.Wait()
	if prepareErr != nil && (workErr == nil || errors.Is(workErr, context.Canceled)) {
		workErr = prepareErr
	}
	canCommit := workErr == nil
	var messages []provider.Message
	for i, call := range calls {
		result := results[sources[i]]
		if result.CallID == "" {
			continue
		}
		if result.CallID != call.Request.CallID {
			var err error
			result, err = p.rebind(call, result)
			if err != nil {
				return nil, err
			}
		}
		if sources[i] != i || results[i].CallID != call.Request.CallID {
			if err := p.Record(durable, call.Key+":stored", "tool_result", result); err != nil {
				return nil, err
			}
		}
		if canCommit {
			if err := p.Record(durable, call.Key+":result", "message", result.Message); err != nil {
				return nil, err
			}
			messages = append(messages, result.Message)
		}
		if key := call.CacheKey(); key != "" && result.Cacheable && canCommit {
			if _, ok := cached[key]; !ok {
				cached[key] = result
			}
		}
	}
	return messages, workErr
}

// Resume executes a previously approved invocation under its original identity.
func (p Pipeline) Resume(ctx context.Context, call Call, cached map[string]Result) (Result, error) {
	if result, ok := cached[call.CacheKey()]; ok {
		return p.rebind(call, result)
	}
	prepared, err := p.prepare(ctx, call)
	if err != nil {
		return Result{}, err
	}
	return p.invoke(ctx, ctx, call, prepared)
}

// Request approvals in model order while approved reads run in parallel.
// Workspace surfaces one pending permission at a time.
func (p Pipeline) prepare(ctx context.Context, call Call) (*agent.CapabilityResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req := call.Request
	result := &agent.CapabilityResult{Status: "DENIED"}
	switch {
	case p.Allowed != nil && !p.Allowed(req.Name):
		result.Error = &agent.CapabilityError{Code: "CAPABILITY_NOT_ALLOWED", Message: "Capability is outside the run tool scope"}
	case !json.Valid(req.Args) || !strings.HasPrefix(strings.TrimSpace(string(req.Args)), "{"):
		result.Error = &agent.CapabilityError{Code: "INVALID_REQUEST", Message: "Tool arguments must be a JSON object"}
	default:
		description := []rune(string(req.Args))
		prompt := string(description[:min(len(description), 1000)])
		if len(description) > 1000 {
			prompt += "…"
		}
		approved, err := p.Approve(ctx, agent.PermissionRequest{
			RunID: req.RunID, ID: call.PermissionID(), Tool: req.Name, Description: &prompt, CreatedAt: time.Now().UTC(),
		})
		if err != nil || approved {
			return nil, err
		}
		result.Error = &agent.CapabilityError{Code: "PERMISSION_DENIED", Message: "The user denied this tool request"}
	}
	return result, nil
}

func (p Pipeline) invoke(ctx, durable context.Context, call Call, prepared *agent.CapabilityResult) (Result, error) {
	if prepared != nil {
		return p.Format(durable, call, *prepared, call.ReadOnly())
	}
	req := call.Request
	if err := p.Record(ctx, call.Key+":started", "tool_started", map[string]string{"callId": req.CallID, "toolName": req.Name}); err != nil {
		return Result{}, err
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	invokeCtx, cancel := context.WithTimeout(ctx, timeout)
	result := p.Invoke(invokeCtx, req)
	cause := invokeCtx.Err()
	cancel()
	if cause != nil && result.Status != "SUCCEEDED" {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		if !call.ReadOnly() && p.MutationReceipt != nil {
			receipt, found, err := p.MutationReceipt(durable, req)
			if err != nil {
				return Result{}, err
			}
			if found {
				return p.Format(durable, call, receipt, false)
			}
		}
		if !call.ReadOnly() {
			return p.Format(durable, call, RecoveryResult("verify_before_retry"), false)
		}
		result = agent.CapabilityResult{Status: "FAILED", Error: &agent.CapabilityError{Code: "TOOL_TIMEOUT", Message: "Tool execution exceeded its time limit"}}
	}
	if err := p.Record(durable, call.Key+":finished", "tool_finished", map[string]string{
		"callId": req.CallID, "toolName": req.Name, "status": result.Status,
	}); err != nil {
		return Result{}, err
	}
	return p.Format(durable, call, result, call.ReadOnly())
}

func RecoveryResult(code string) agent.CapabilityResult {
	descriptions := map[string]string{
		"not_started":         "The original tool invocation never started.",
		"safe_to_retry":       "The original read did not close and can be retried.",
		"verify_before_retry": "The original write may have taken effect. Verify its outcome before retrying.",
	}
	return agent.CapabilityResult{Status: "INCOMPLETE", Error: &agent.CapabilityError{Code: code, Message: descriptions[code]}}
}

type reference struct {
	Protocol string `json:"protocolVersion"`
	RunID    string `json:"runId"`
	CallID   string `json:"callId"`
	Status   string `json:"status"`
	Ref      string `json:"resultRef"`
	Preview  string `json:"preview"`
}

func (p Pipeline) Format(ctx context.Context, call Call, data agent.CapabilityResult, cacheable bool) (Result, error) {
	req := call.Request
	data.Protocol, data.RunID, data.CallID = req.Protocol, req.RunID, req.CallID
	raw, err := json.Marshal(data)
	if err != nil {
		return Result{}, err
	}
	limit := p.MaxResultBytes
	if limit <= 0 {
		limit = DefaultMaxResultBytes
	}
	if len(raw) > limit {
		if p.Objects == nil {
			return Result{}, errors.New("tool result exceeds limit and no result store is configured")
		}
		ref := reference{Protocol: req.Protocol, RunID: req.RunID, CallID: req.CallID, Status: data.Status,
			Ref: "harness/results/" + req.RunID + "/" + req.CallID + ".json"}
		envelope, err := json.Marshal(ref)
		if err != nil {
			return Result{}, err
		}
		if len(envelope) > limit {
			return Result{}, errors.New("tool result limit is smaller than its reference envelope")
		}
		preview := []rune(string(raw[:min(len(raw), limit)]))
		low, high := 0, len(preview)
		for low < high {
			mid := (low + high + 1) / 2
			ref.Preview = string(preview[:mid])
			bounded, err := json.Marshal(ref)
			if err != nil {
				return Result{}, err
			}
			if len(bounded) <= limit {
				low, envelope = mid, bounded
			} else {
				high = mid - 1
			}
		}
		if err := p.Objects.PutResult(ctx, ref.Ref, raw); err != nil {
			return Result{}, err
		}
		raw = envelope
	}
	return Result{CallID: req.CallID, Cacheable: cacheable,
		Message: provider.Message{Role: "tool", ToolCallID: call.ProviderID, Content: string(raw)}}, nil
}

func (p Pipeline) rebind(call Call, result Result) (Result, error) {
	var content map[string]json.RawMessage
	if err := json.Unmarshal([]byte(result.Message.Content), &content); err != nil {
		return Result{}, err
	}
	content["callId"], _ = json.Marshal(call.Request.CallID)
	raw, err := json.Marshal(content)
	if err != nil {
		return Result{}, err
	}
	result.CallID = call.Request.CallID
	result.Message.ToolCallID = call.ProviderID
	result.Message.Content = string(raw)
	return result, nil
}

// ValidResult accepts H1 messages as well as H2's separately stored results.
func ValidResult(call Call, result provider.Message) bool {
	return result.Role == "tool" && result.ToolCallID == call.ProviderID &&
		utf8.ValidString(result.Content) && json.Valid([]byte(result.Content))
}

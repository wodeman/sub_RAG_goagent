package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/recovery"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/tool"
)

type Hooks struct {
	BuildRequest      func(context.Context, []provider.Tool) (provider.Request, []store.MemoryRef, error)
	Lifecycle         func(context.Context, string, string) error
	Record            tool.Record
	Approve           func(context.Context, agent.PermissionRequest) (bool, error)
	Invoke            func(context.Context, agent.CapabilityRequest) agent.CapabilityResult
	Recovery          func(context.Context) (recovery.State, error)
	PermissionExists  func(context.Context, string) (bool, error)
	AbandonPermission func(context.Context, string) error
	MutationReceipt   func(context.Context, agent.CapabilityRequest) (agent.CapabilityResult, bool, error)
	Gate              func(context.Context, bool) ([]provider.Message, error)
	Phase             func(context.Context) (context.Context, func())
}

type Loop struct {
	Provider provider.LLMProvider
	Tools    []provider.Tool
	Hooks    Hooks
	Pipeline tool.Pipeline
}

var (
	ErrCancelled      = errors.New("agent run cancelled")
	ErrSteered        = errors.New("agent run steered")
	ErrPauseRequested = errors.New("agent run pause requested")
	ErrPaused         = errors.New("agent run paused")
)

func (l Loop) Run(ctx context.Context, run agent.Run, history []provider.Message) (projectionErr error) {
	terminal, code := "AgentRunIncomplete", ""
	defer func() {
		if recover() != nil {
			terminal, code = "AgentRunFailed", "HARNESS_PANIC"
		}
		if errors.Is(context.Cause(ctx), ErrCancelled) {
			terminal, code = "AgentRunCancelled", ""
		} else if ctx.Err() != nil || terminal == "" {
			return
		}
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		projectionErr = l.Hooks.Lifecycle(finish, terminal, code)
	}()
	if run.Status == agent.Pending {
		if err := l.Hooks.Lifecycle(ctx, "AgentRunStarted", ""); err != nil {
			return err
		}
	}
	if err := l.turns(ctx, run, history); err == nil {
		terminal = "AgentRunSucceeded"
	} else if errors.Is(err, ErrPaused) {
		terminal = ""
	}
	return
}

func (l Loop) turns(ctx context.Context, run agent.Run, history []provider.Message) error {
	var allowed []string
	if err := json.Unmarshal(run.AllowedTools, &allowed); err != nil {
		return err
	}
	var tools []provider.Tool
	for _, candidate := range l.Tools {
		if slices.Contains(allowed, candidate.Name) {
			tools = append(tools, candidate)
		}
	}
	pipeline := l.Pipeline
	pipeline.Record, pipeline.Approve, pipeline.Invoke = l.Hooks.Record, l.Hooks.Approve, l.Hooks.Invoke
	pipeline.Allowed = func(name string) bool {
		return slices.ContainsFunc(tools, func(candidate provider.Tool) bool { return candidate.Name == name })
	}
	pipeline.MutationReceipt = l.Hooks.MutationReceipt
	state := recovery.State{Cache: make(map[string]tool.Result)}
	if l.Hooks.Recovery != nil {
		var err error
		state, err = l.Hooks.Recovery(ctx)
		if err != nil {
			return err
		}
	}
	if !state.HasUser {
		user := provider.Message{Role: "user", Content: run.Instruction}
		if err := l.Hooks.Record(ctx, "user", "message", user); err != nil {
			return err
		}
		state.Messages = append(state.Messages, user)
	}

	gate := l.Hooks.Gate
	if gate == nil {
		gate = func(ctx context.Context, _ bool) ([]provider.Message, error) { return nil, ctx.Err() }
	}
	phase := l.Hooks.Phase
	if phase == nil {
		phase = func(ctx context.Context) (context.Context, func()) { return ctx, func() {} }
	}
	for attempts := 0; attempts < 12; attempts++ {
		if _, err := gate(ctx, false); err != nil {
			return err
		}
		if len(state.Pending) != 0 {
			work, stop := phase(ctx)
			err := recovery.Close(ctx, pipeline, &state, l.Hooks.MutationReceipt,
				func(_ context.Context, slot recovery.Slot) (tool.Result, error) {
					if errors.Is(context.Cause(work), ErrSteered) {
						return tool.Result{}, l.Hooks.AbandonPermission(ctx, slot.Call.PermissionID())
					}
					if work.Err() != nil {
						return tool.Result{}, context.Cause(work)
					}
					exists, err := l.Hooks.PermissionExists(work, slot.Call.PermissionID())
					if err != nil || (!exists && run.Status != agent.Paused) {
						return tool.Result{}, err
					}
					return pipeline.Resume(work, slot.Call, state.Cache)
				})
			cause := context.Cause(work)
			stop()
			if err != nil {
				if !interrupted(cause) {
					return err
				}
				state, err = l.Hooks.Recovery(ctx)
				if err != nil {
					return err
				}
				continue
			}
		}
		steering, err := gate(ctx, true)
		if err != nil {
			return err
		}
		state.Messages = append(state.Messages, steering...)
		if state.Final && len(steering) == 0 {
			return nil
		}
		state.Final = false
		id := fmt.Sprintf("turn:%d", state.NextTurn)
		state.NextTurn++
		if err := l.Hooks.Record(ctx, id+":attempt", "model_attempt", nil); err != nil {
			return err
		}
		work, stop := phase(ctx)
		assistant, err := l.modelTurn(work, id, append(slices.Clone(history), state.Messages...), tools)
		cause := context.Cause(work)
		stop()
		if interrupted(cause) {
			continue
		}
		if err != nil {
			return err
		}
		calls := make([]tool.Call, len(assistant.ToolCalls))
		ids := make(map[string]bool)
		for i, call := range assistant.ToolCalls {
			if call.ID == "" || ids[call.ID] {
				return errors.New("provider returned a missing or duplicate tool call ID")
			}
			ids[call.ID] = true
			calls[i] = tool.NewCall(run.ID, id, i, call)
		}
		if err := l.Hooks.Record(ctx, id+":assistant", "message", assistant); err != nil {
			return err
		}
		state.Messages = append(state.Messages, assistant)
		state.Final = len(calls) == 0
		if state.Final {
			steering, err := gate(ctx, true)
			if err != nil || len(steering) == 0 {
				return err
			}
			state.Messages = append(state.Messages, steering...)
			state.Final = false
			continue
		}
		for _, call := range calls {
			if err := l.Hooks.Record(ctx, call.Key+":intent", "tool_intent", map[string]string{
				"callId": call.Request.CallID, "providerCallId": call.ProviderID, "toolName": call.Request.Name,
			}); err != nil {
				return err
			}
		}
		work, stop = phase(ctx)
		results, err := pipeline.Dispatch(work, ctx, calls, state.Cache)
		cause = context.Cause(work)
		stop()
		if interrupted(cause) && err != nil {
			state, err = l.Hooks.Recovery(ctx)
			if err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		state.Messages = append(state.Messages, results...)
	}
	return errors.New("harness reached model turn limit")
}

func interrupted(cause error) bool {
	return errors.Is(cause, ErrSteered) || errors.Is(cause, ErrPauseRequested)
}

func (l Loop) modelTurn(ctx context.Context, id string, messages []provider.Message, tools []provider.Tool) (provider.Message, error) {
	assistant := provider.Message{Role: "assistant"}
	req := provider.Request{Messages: messages, Tools: tools}
	if l.Hooks.BuildRequest != nil {
		var err error
		req, assistant.MemoryRefs, err = l.Hooks.BuildRequest(ctx, tools)
		if err != nil {
			return assistant, err
		}
	}
	events, err := l.Provider.Stream(ctx, req)
	if err != nil {
		return assistant, err
	}
	var text, reasoning strings.Builder
	for index := 0; ; index++ {
		select {
		case <-ctx.Done():
			return assistant, ctx.Err()
		case event, ok := <-events:
			if !ok {
				return assistant, errors.New("provider closed without a terminal event")
			}
			switch event.Kind {
			case provider.TextDelta:
				text.WriteString(event.Text)
				reasoning.WriteString(event.ReasoningContent)
				if text.Len()+reasoning.Len() > 2<<20 {
					return assistant, errors.New("model response exceeds size limit")
				}
				err := l.Hooks.Record(ctx, fmt.Sprintf("%s:delta:%d", id, index), "text_delta", map[string]string{
					"responseId": id, "delta": event.Text, "reasoning_content": event.ReasoningContent,
				})
				if err != nil {
					return assistant, err
				}
			case provider.ToolCall:
				assistant.ToolCalls = append(assistant.ToolCalls, event.Call)
			case provider.Usage:
				if err := l.Hooks.Record(ctx, id+":usage", "usage", event.Usage); err != nil {
					return assistant, err
				}
			case provider.Done:
				assistant.Content, assistant.ReasoningContent = text.String(), reasoning.String()
				if event.ResponseItems != nil {
					assistant.Content, assistant.ResponseItems = event.Text, event.ResponseItems
				}
				return assistant, nil
			case provider.Error:
				if event.Err == nil {
					event.Err = errors.New("provider stream failed")
				}
				return assistant, event.Err
			}
		}
	}
}

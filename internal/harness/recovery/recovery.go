package recovery

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/tool"
)

type Slot struct {
	Call       tool.Call
	Result     tool.Result
	Dispatched bool
	Committed  bool
}

type State struct {
	Messages []provider.Message
	Pending  []Slot
	Cache    map[string]tool.Result
	NextTurn int
	Final    bool
	HasUser  bool
}

func Decode(event store.Event, payload any) error {
	if err := json.Unmarshal(event.Payload, payload); err != nil {
		return fmt.Errorf("decode harness event %s: %w", event.Key, err)
	}
	return nil
}

// Rebuild validates the durable transcript and pairs provider call IDs with
// stable invocation IDs. Only its last assistant batch may be uncommitted.
func Rebuild(events []store.Event) (State, error) {
	state := State{Cache: make(map[string]tool.Result)}
	byKey := make(map[string]store.Event, len(events))
	for _, event := range events {
		byKey[event.Key] = event
	}
	for _, event := range events {
		key := strings.TrimPrefix(event.Key, event.RunID+":")
		if strings.HasPrefix(key, "turn:") {
			parts := strings.SplitN(key, ":", 3)
			if turn, err := strconv.Atoi(parts[1]); err == nil && turn >= state.NextTurn {
				state.NextTurn = turn + 1
			}
		}
		if event.Type != "message" && event.Type != "steer_message" {
			continue
		}
		var msg provider.Message
		if err := Decode(event, &msg); err != nil {
			return State{}, err
		}
		if msg.Role == "tool" {
			// Tool messages are reconstructed at their assistant batch in model order.
			continue
		}
		if len(state.Pending) != 0 {
			return State{}, fmt.Errorf("message %s follows an unclosed tool batch", event.Key)
		}
		state.Messages = append(state.Messages, msg)
		if msg.Role == "user" && key == "user" {
			state.HasUser = true
		}
		state.Final = msg.Role == "assistant" && len(msg.ToolCalls) == 0
		if len(msg.ToolCalls) == 0 {
			continue
		}
		turn := strings.TrimSuffix(key, ":assistant")
		var slots []Slot
		var missing bool
		ids := make(map[string]bool)
		for i, providerCall := range msg.ToolCalls {
			call := tool.NewCall(event.RunID, turn, i, providerCall)
			if call.ProviderID == "" || ids[call.ProviderID] {
				return State{}, fmt.Errorf("invalid provider call ID on %s", call.Key)
			}
			ids[call.ProviderID] = true
			prefix := event.RunID + ":" + call.Key
			slot := Slot{Call: call}
			if intent, ok := byKey[prefix+":intent"]; ok {
				var payload struct{ CallID, ProviderCallID string }
				if err := Decode(intent, &payload); err != nil {
					return State{}, err
				}
				if payload.CallID != call.Request.CallID || payload.ProviderCallID != call.ProviderID {
					return State{}, fmt.Errorf("tool intent does not match %s", call.Key)
				}
			}
			if started, ok := byKey[prefix+":started"]; ok {
				var payload struct{ CallID string }
				if err := Decode(started, &payload); err != nil {
					return State{}, err
				}
				if payload.CallID != call.Request.CallID {
					return State{}, fmt.Errorf("dispatch ID mismatch on %s", call.Key)
				}
				slot.Dispatched = true
			}
			if saved, ok := byKey[prefix+":stored"]; ok {
				if err := Decode(saved, &slot.Result); err != nil {
					return State{}, err
				}
				if slot.Result.CallID != call.Request.CallID || !tool.ValidResult(call, slot.Result.Message) {
					return State{}, fmt.Errorf("stored result does not match %s", call.Key)
				}
			}
			if committed, ok := byKey[prefix+":result"]; ok {
				var result provider.Message
				if err := Decode(committed, &result); err != nil {
					return State{}, err
				}
				if missing || !tool.ValidResult(call, result) || (slot.Result.CallID != "" && !sameMessage(slot.Result.Message, result)) {
					return State{}, fmt.Errorf("invalid ordered tool commit on %s", call.Key)
				}
				if slot.Result.CallID == "" {
					slot.Result = tool.Result{CallID: call.Request.CallID, Message: result, Cacheable: call.ReadOnly()}
				}
				slot.Committed = true
				state.Messages = append(state.Messages, result)
			} else {
				missing = true
				slots = append(slots, slot)
			}
			if cacheKey := call.CacheKey(); cacheKey != "" && slot.Result.Cacheable && slot.Committed {
				if _, exists := state.Cache[cacheKey]; !exists {
					state.Cache[cacheKey] = slot.Result
				}
			}
		}
		state.Pending = slots
	}
	return state, nil
}

// Close writes one model message per pending call, in original order. The
// receipt lookup reads existing facts and must never invoke a write.
func Close(ctx context.Context, pipeline tool.Pipeline, state *State,
	receipt func(context.Context, agent.CapabilityRequest) (agent.CapabilityResult, bool, error),
	resume func(context.Context, Slot) (tool.Result, error),
) error {
	for _, slot := range state.Pending {
		call, result := slot.Call, slot.Result
		if result.CallID == "" {
			var err error
			switch {
			case !slot.Dispatched:
				if resume != nil {
					result, err = resume(ctx, slot)
				}
				if err == nil && result.CallID == "" {
					result, err = pipeline.Format(ctx, call, tool.RecoveryResult("not_started"), false)
				}
			case call.ReadOnly():
				result, err = pipeline.Format(ctx, call, tool.RecoveryResult("safe_to_retry"), false)
			default:
				recovered := tool.RecoveryResult("verify_before_retry")
				if receipt != nil {
					value, found, lookupErr := receipt(ctx, call.Request)
					if lookupErr != nil {
						return lookupErr
					}
					if found {
						recovered = value
					}
				}
				result, err = pipeline.Format(ctx, call, recovered, false)
			}
			if err != nil {
				return err
			}
			if err := pipeline.Record(ctx, call.Key+":stored", "tool_result", result); err != nil {
				return err
			}
		}
		if err := pipeline.Record(ctx, call.Key+":result", "message", result.Message); err != nil {
			return err
		}
		state.Messages = append(state.Messages, result.Message)
		if key := call.CacheKey(); key != "" && result.Cacheable {
			if _, exists := state.Cache[key]; !exists {
				state.Cache[key] = result
			}
		}
	}
	state.Pending = nil
	return nil
}

func sameMessage(a, b provider.Message) bool {
	return a.Role == b.Role && a.ToolCallID == b.ToolCallID && a.Content == b.Content
}

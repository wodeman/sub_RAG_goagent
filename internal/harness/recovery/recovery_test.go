package recovery

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/tool"
)

func TestCrashWindowsAndContinuationReplay(t *testing.T) {
	ctx := t.Context()
	const run = "run"
	const turn = "turn:0"
	var events []store.Event
	record := func(_ context.Context, key, kind string, payload any) error {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		events = append(events, store.Event{RunID: run, SessionID: "session", Seq: int64(len(events) + 1), Key: run + ":" + key, Type: kind, Payload: raw})
		return nil
	}
	save := func(key, kind string, payload any) {
		t.Helper()
		if err := record(ctx, key, kind, payload); err != nil {
			t.Fatal(err)
		}
	}
	save("user", "message", provider.Message{Role: "user", Content: "keep the original instruction"})
	assistant := provider.Message{Role: "assistant"}
	var calls []tool.Call
	for i, name := range []string{"search_workspace", "list_folder", "get_document", "update_document", "create_document", "list_folder", "get_document"} {
		pc := provider.Call{ID: fmt.Sprintf("provider-%d", i)}
		pc.Function.Name, pc.Function.Arguments = name, fmt.Sprintf(`{"id":%d}`, i)
		assistant.ToolCalls = append(assistant.ToolCalls, pc)
		calls = append(calls, tool.NewCall(run, turn, i, pc))
	}
	save(turn+":assistant", "message", assistant)
	for _, call := range calls {
		save(call.Key+":intent", "tool_intent", map[string]string{"callId": call.Request.CallID, "providerCallId": call.ProviderID})
	}
	for _, i := range []int{0, 2, 3, 4} {
		call := calls[i]
		save(call.Key+":started", "tool_started", map[string]string{"callId": call.Request.CallID})
	}
	p := tool.Pipeline{Record: record}
	stored, err := p.Format(ctx, calls[0], agent.CapabilityResult{Status: "SUCCEEDED", Data: "stored-output"}, true)
	if err != nil {
		t.Fatal(err)
	}
	save(calls[0].Key+":stored", "tool_result", stored)
	state, err := Rebuild(events)
	if err != nil || len(state.Pending) != 7 || state.NextTurn != 1 || !state.HasUser {
		t.Fatalf("bad pre-recovery state: %+v err=%v", state, err)
	}
	var receiptIDs, permissionIDs []string
	err = Close(ctx, p, &state,
		func(_ context.Context, req agent.CapabilityRequest) (agent.CapabilityResult, bool, error) {
			receiptIDs = append(receiptIDs, req.CallID)
			if req.CallID == calls[3].Request.CallID {
				return agent.CapabilityResult{Status: "SUCCEEDED", Data: "receipt-output"}, true, nil
			}
			return agent.CapabilityResult{}, false, nil
		},
		func(ctx context.Context, slot Slot) (tool.Result, error) {
			permissionIDs = append(permissionIDs, slot.Call.PermissionID())
			switch slot.Call.Key {
			case calls[5].Key:
				return p.Format(ctx, slot.Call, agent.CapabilityResult{Status: "SUCCEEDED", Data: "approved before restart"}, true)
			case calls[6].Key:
				return p.Format(ctx, slot.Call, agent.CapabilityResult{Status: "DENIED", Error: &agent.CapabilityError{Code: "PERMISSION_DENIED"}}, true)
			}
			return tool.Result{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(receiptIDs, []string{calls[3].Request.CallID, calls[4].Request.CallID}) ||
		!slices.Equal(permissionIDs, []string{calls[1].PermissionID(), calls[5].PermissionID(), calls[6].PermissionID()}) {
		t.Fatalf("wrong lookups: receipts=%v permissions=%v", receiptIDs, permissionIDs)
	}
	replay, err := Rebuild(events)
	if err != nil || len(replay.Pending) != 0 || len(replay.Messages) != 9 || len(replay.Cache) != 3 {
		t.Fatalf("bad recovered state: %+v err=%v", replay, err)
	}
	for i, want := range []string{"stored-output", "not_started", "safe_to_retry", "receipt-output", "verify_before_retry", "approved before restart", "PERMISSION_DENIED"} {
		got := replay.Messages[i+2]
		if got.ToolCallID != calls[i].ProviderID || !strings.Contains(got.Content, want) || !strings.Contains(got.Content, calls[i].Request.CallID) {
			t.Fatalf("call %d got %+v, want %q", i, got, want)
		}
	}
}

func TestRejectOutOfOrderAndMismatchedResults(t *testing.T) {
	const key = "run:turn:0"
	var a, b provider.Call
	a.ID, b.ID = "first", "second"
	makeEvent := func(key string, msg provider.Message) store.Event {
		raw, _ := json.Marshal(msg)
		return store.Event{RunID: "run", Key: key, Type: "message", Payload: raw}
	}
	start := makeEvent(key+":assistant", provider.Message{Role: "assistant", ToolCalls: []provider.Call{a, b}})
	for _, test := range []struct{ index, id string }{{"1", "second"}, {"0", "wrong"}} {
		if _, err := Rebuild([]store.Event{start, makeEvent(key+":tool:"+test.index+":result", provider.Message{
			Role: "tool", ToolCallID: test.id, Content: `{}`,
		})}); err == nil {
			t.Fatalf("accepted inconsistent tool commit: %+v", test)
		}
	}
}

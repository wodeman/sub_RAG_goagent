package loop

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
)

type modelFunc func(context.Context, provider.Request) (<-chan provider.StreamEvent, error)

func (f modelFunc) Stream(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	return f(ctx, req)
}

func scripted(events ...provider.StreamEvent) (<-chan provider.StreamEvent, error) {
	ch := make(chan provider.StreamEvent, len(events))
	for _, event := range events {
		ch <- event
	}
	close(ch)
	return ch, nil
}

func TestRunLifecycleApprovalToolAndFinalAnswer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	prompt := make(chan agent.PermissionRequest, 1)
	approval := make(chan bool, 1)
	invoked := make(chan agent.CapabilityRequest, 1)
	ended := make(chan error, 1)
	var status []string
	var output []string
	l := Loop{
		Tools: []provider.Tool{{Name: "list_folder"}, {Name: "update_document"}},
		Provider: modelFunc(func(_ context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
			if len(req.Tools) != 1 || req.Tools[0].Name != "list_folder" {
				t.Error("model received out-of-scope tools")
			}
			if len(req.Messages) == 1 {
				call := provider.Call{ID: "provider-id", Type: "function"}
				call.Function.Name, call.Function.Arguments = "list_folder", `{}`
				return scripted(provider.StreamEvent{Kind: provider.TextDelta, Text: "Checking"},
					provider.StreamEvent{Kind: provider.ToolCall, Call: call}, provider.StreamEvent{Kind: provider.Done})
			}
			last := req.Messages[len(req.Messages)-1]
			if last.Role != "tool" || last.ToolCallID != "provider-id" || !json.Valid([]byte(last.Content)) {
				t.Errorf("invalid model tool result: %+v", last)
			}
			return scripted(provider.StreamEvent{Kind: provider.TextDelta, Text: "Folder listed"}, provider.StreamEvent{Kind: provider.Done})
		}),
		Hooks: Hooks{
			Lifecycle: func(_ context.Context, kind, code string) error {
				status = append(status, kind)
				if code != "" {
					t.Errorf("unexpected lifecycle failure: %s", code)
				}
				return nil
			},
			Record: func(_ context.Context, _, kind string, data any) error {
				if kind == "text_delta" {
					output = append(output, data.(map[string]string)["delta"])
				}
				return nil
			},
			Approve: func(ctx context.Context, p agent.PermissionRequest) (bool, error) {
				prompt <- p
				select {
				case decision := <-approval:
					return decision, nil
				case <-ctx.Done():
					return false, ctx.Err()
				}
			},
			Invoke: func(_ context.Context, call agent.CapabilityRequest) agent.CapabilityResult {
				if !slices.Equal(status, []string{"AgentRunStarted"}) {
					t.Error("tool executed before RUNNING projection")
				}
				invoked <- call
				return agent.CapabilityResult{Status: "SUCCEEDED", Data: map[string]string{"name": "notes"}}
			},
		},
	}
	go func() {
		ended <- l.Run(ctx, agent.Run{ID: "run", Instruction: "List my folder", AllowedTools: json.RawMessage(`["list_folder"]`)}, nil)
	}()
	select {
	case p := <-prompt:
		if p.Tool != "list_folder" {
			t.Fatalf("approval for %s", p.Tool)
		}
	case <-ctx.Done():
		t.Fatal("permission was never requested")
	}
	select {
	case <-invoked:
		t.Fatal("tool executed before approval")
	default:
	}
	approval <- true
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("run never finished")
	}
	select {
	case call := <-invoked:
		if call.Name != "list_folder" || call.RunID != "run" {
			t.Fatalf("unexpected call %+v", call)
		}
	default:
		t.Fatal("tool never invoked")
	}
	if !slices.Equal(status, []string{"AgentRunStarted", "AgentRunSucceeded"}) || !slices.Equal(output, []string{"Checking", "Folder listed"}) {
		t.Fatalf("unexpected lifecycle or output: %v %v", status, output)
	}
}

func TestRunRecoversModelPanic(t *testing.T) {
	done := make(chan [2]string, 1)
	l := Loop{
		Provider: modelFunc(func(context.Context, provider.Request) (<-chan provider.StreamEvent, error) { panic("fixture") }),
		Hooks: Hooks{
			Lifecycle: func(_ context.Context, kind, code string) error {
				if kind != "AgentRunStarted" {
					done <- [2]string{kind, code}
				}
				return nil
			},
			Record: func(context.Context, string, string, any) error { return nil },
		},
	}
	go l.Run(context.Background(), agent.Run{AllowedTools: json.RawMessage("[]")}, nil)
	select {
	case terminal := <-done:
		if terminal != [2]string{"AgentRunFailed", "HARNESS_PANIC"} {
			t.Fatalf("unexpected terminal projection: %v", terminal)
		}
	case <-time.After(time.Second):
		t.Fatal("panicking run did not project terminal state")
	}
}

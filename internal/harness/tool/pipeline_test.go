package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
)

func fixtureCall(turn string, i int, name, args string) Call {
	var c provider.Call
	c.ID = fmt.Sprintf("%s-provider-%d", turn, i)
	c.Function.Name, c.Function.Arguments = name, args
	return NewCall("run-test", turn, i, c)
}

func approve(context.Context, agent.PermissionRequest) (bool, error) { return true, nil }

func TestParallelReadPartitionsAndOrderedCommit(t *testing.T) {
	const delay = 95 * time.Millisecond
	calls := []Call{
		fixtureCall("turn:0", 0, "search_workspace", `{}`),
		fixtureCall("turn:0", 1, "list_folder", `{}`),
		fixtureCall("turn:0", 2, "get_document", `{}`),
		fixtureCall("turn:0", 3, "update_document", `{}`),
		fixtureCall("turn:0", 4, "list_folder", `{"folderId":1}`),
	}
	run := func(workers int) time.Duration {
		var lock sync.Mutex
		var active, peak, firstReads, committed int
		var writeStarted, writeFinished bool
		pipeline := Pipeline{Approve: approve, MaxWorkers: workers,
			Record: func(_ context.Context, _, kind string, v any) error {
				if kind == "message" {
					msg := v.(provider.Message)
					if msg.ToolCallID != calls[committed].ProviderID {
						t.Errorf("tool commit %d carried %s", committed, msg.ToolCallID)
					}
					committed++
				}
				return nil
			},
			Invoke: func(_ context.Context, req agent.CapabilityRequest) agent.CapabilityResult {
				lock.Lock()
				active++
				peak = max(peak, active)
				switch req.CallID {
				case calls[3].Request.CallID:
					if firstReads != 3 || active != 1 {
						t.Error("write overlapped the first read partition")
					}
					writeStarted = true
				case calls[4].Request.CallID:
					if !writeFinished {
						t.Error("a read crossed the write barrier")
					}
				default:
					if writeStarted {
						t.Error("write started before a preceding read")
					}
				}
				lock.Unlock()
				if req.CallID == calls[0].Request.CallID || req.CallID == calls[1].Request.CallID || req.CallID == calls[2].Request.CallID {
					time.Sleep(delay)
				}
				lock.Lock()
				active--
				switch req.CallID {
				case calls[3].Request.CallID:
					writeFinished = true
				case calls[4].Request.CallID:
				default:
					firstReads++
				}
				lock.Unlock()
				return agent.CapabilityResult{Status: "SUCCEEDED"}
			}}
		start := time.Now()
		result, err := pipeline.Dispatch(t.Context(), t.Context(), calls, map[string]Result{})
		if err != nil || len(result) != len(calls) || committed != len(calls) || peak != workers {
			t.Fatalf("workers=%d peak=%d results=%d commits=%d err=%v", workers, peak, len(result), committed, err)
		}
		return time.Since(start)
	}
	serial := run(1)
	parallel := run(3)
	t.Logf("three reads serial=%s parallel=%s", serial, parallel)
	if parallel >= serial*2/3 {
		t.Fatalf("parallel run did not substantially overlap: %s vs %s", parallel, serial)
	}
}

type objectSink map[string][]byte

func (s objectSink) PutResult(_ context.Context, ref string, raw []byte) error {
	s[ref] = slices.Clone(raw)
	return nil
}

func TestDedupCanonicalArgumentsAndBoundedObjectReference(t *testing.T) {
	objects := objectSink{}
	invocations := 0
	oversized := strings.Repeat("汉🌱\\\"", 1000)
	p := Pipeline{MaxResultBytes: 512, Objects: objects, Approve: approve,
		Record: func(context.Context, string, string, any) error { return nil },
		Invoke: func(context.Context, agent.CapabilityRequest) agent.CapabilityResult {
			invocations++
			return agent.CapabilityResult{Status: "SUCCEEDED", Data: oversized}
		},
	}
	first := fixtureCall("turn:0", 0, "get_document", `{"versionId":9007199254740993,"documentId":1}`)
	duplicate := fixtureCall("turn:0", 1, "get_document", `{ "documentId":1, "versionId":9007199254740993 }`)
	later := fixtureCall("turn:1", 0, "get_document", `{"documentId":1,"versionId":9007199254740993}`)
	distinct := fixtureCall("turn:1", 1, "get_document", `{"documentId":1,"versionId":9007199254740992}`)
	cache := make(map[string]Result)
	batch1, err := p.Dispatch(t.Context(), t.Context(), []Call{first, duplicate}, cache)
	if err != nil {
		t.Fatal(err)
	}
	batch2, err := p.Dispatch(t.Context(), t.Context(), []Call{later, distinct}, cache)
	if err != nil {
		t.Fatal(err)
	}
	if invocations != 2 || len(objects) != 2 {
		t.Fatalf("invocations=%d objects=%d", invocations, len(objects))
	}
	all := append(batch1, batch2...)
	for i, call := range []Call{first, duplicate, later, distinct} {
		msg := all[i]
		var ref reference
		if !ValidResult(call, msg) || len(msg.Content) > 512 || json.Unmarshal([]byte(msg.Content), &ref) != nil ||
			ref.CallID != call.Request.CallID || ref.Preview == "" {
			t.Fatalf("bad preview: %s", msg.Content)
		}
		var full agent.CapabilityResult
		if json.Unmarshal(objects[ref.Ref], &full) != nil || full.Data != oversized {
			t.Fatalf("unusable object reference: %s", ref.Ref)
		}
	}
}

func TestToolTimeout(t *testing.T) {
	call := fixtureCall("turn:0", 0, "list_folder", `{}`)
	p := Pipeline{Timeout: 20 * time.Millisecond, Approve: approve,
		Record: func(context.Context, string, string, any) error { return nil },
		Invoke: func(ctx context.Context, _ agent.CapabilityRequest) agent.CapabilityResult {
			<-ctx.Done()
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Errorf("tool timeout: %v", ctx.Err())
			}
			return agent.CapabilityResult{Status: "FAILED"}
		}}
	result, err := p.Dispatch(t.Context(), t.Context(), []Call{call}, map[string]Result{})
	if err != nil || len(result) != 1 || !strings.Contains(result[0].Content, "TOOL_TIMEOUT") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestResultPersistsBeforeInterruptedSiblingReturns(t *testing.T) {
	work, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := fixtureCall("turn:0", 0, "list_folder", `{}`)
	second := fixtureCall("turn:0", 1, "get_document", `{}`)
	stored, blocked := make(chan struct{}), make(chan struct{})
	results := make(chan error, 1)
	p := Pipeline{Approve: approve,
		Record: func(_ context.Context, key, kind string, _ any) error {
			if key == first.Key+":stored" {
				close(stored)
			}
			if kind == "message" {
				t.Error("interrupted partition committed a model message")
			}
			return nil
		},
		Invoke: func(ctx context.Context, req agent.CapabilityRequest) agent.CapabilityResult {
			if req.CallID == first.Request.CallID {
				return agent.CapabilityResult{Status: "SUCCEEDED"}
			}
			close(blocked)
			<-ctx.Done()
			return agent.CapabilityResult{Status: "FAILED"}
		},
	}
	go func() {
		_, err := p.Dispatch(work, t.Context(), []Call{first, second}, map[string]Result{})
		results <- err
	}()
	for _, ready := range []chan struct{}{blocked, stored} {
		select {
		case <-ready:
		case <-time.After(time.Second):
			t.Fatal("result did not persist while its sibling was active")
		}
	}
	cancel()
	if err := <-results; !errors.Is(err, context.Canceled) {
		t.Fatalf("dispatch error=%v", err)
	}
}

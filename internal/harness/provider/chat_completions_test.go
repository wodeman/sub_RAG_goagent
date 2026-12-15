package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestChatCompletionsToolFragmentsAndReasoning(t *testing.T) {
	stream := []string{
		`{"choices":[{"index":0,"delta":{"reasoning_content":"checking ","content":"One moment","tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"get_document","arguments":"{\"id\":"}},{"index":0,"id":"call_a","type":"function","function":{"name":"list_folder","arguments":"{\"x\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"folders","tool_calls":[{"index":0,"function":{"arguments":"1}"}},{"index":1,"function":{"arguments":"2}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"total_tokens":9}}`,
		"[DONE]",
	}
	events := adapterEvents(t, stream)
	if len(events) != 6 {
		t.Fatalf("received %d events, want 6", len(events))
	}
	if events[0].Text != "One moment" || events[0].ReasoningContent != "checking " || events[1].ReasoningContent != "folders" {
		t.Fatalf("unexpected text/reasoning events: %+v %+v", events[0], events[1])
	}
	if events[2].Kind != Usage || string(events[2].Usage) != `{"total_tokens":9}` {
		t.Fatalf("usage: %+v", events[2])
	}
	if events[3].Kind != ToolCall || events[3].Call.ID != "call_a" || events[3].Call.Function.Arguments != `{"x":1}` ||
		events[4].Kind != ToolCall || events[4].Call.ID != "call_b" || events[4].Call.Function.Arguments != `{"id":2}` || events[5].Kind != Done {
		t.Fatalf("unexpected call order or terminal event: %+v", events[3:])
	}
}

func TestChatCompletionsRejectsTruncationBeforeAnyToolCall(t *testing.T) {
	good := `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"complete","function":{"name":"list_folder","arguments":"{}"}}]}}]}`
	invalid := `{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"truncated","function":{"name":"get_document","arguments":"{\"id\":"}}]}}]}`
	for _, test := range []struct {
		name   string
		stream []string
		err    string
	}{
		{"EOF with valid JSON but no terminal", []string{good}, "terminal event"},
		{"terminal with invalid JSON", []string{good, invalid, `{"choices":[{"finish_reason":"tool_calls"}]}`, "[DONE]"}, "invalid tool call"},
		{"unsuccessful finish", []string{good, `{"choices":[{"finish_reason":"length"}]}`, "[DONE]"}, "finish reason"},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := adapterEvents(t, test.stream)
			if len(events) != 1 || events[0].Kind != Error || !strings.Contains(events[0].Err.Error(), test.err) {
				t.Fatalf("expected a single explicit %q error, got %+v", test.err, events)
			}
		})
	}
}

func adapterEvents(t *testing.T, stream []string) []StreamEvent {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Accept") != "text/event-stream" {
			t.Error("invalid Chat Completions request")
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		for _, data := range stream {
			fmt.Fprintf(w, "data: %s\r\n\r\n", data)
		}
	}))
	defer server.Close()
	adapter := ChatCompletionsAdapter{Endpoint: server.URL + "/v1/chat/completions", Model: "test-model"}
	events, err := adapter.Stream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "List folder"}}})
	if err != nil {
		t.Fatal(err)
	}
	var result []StreamEvent
	for event := range events {
		result = append(result, event)
	}
	return result
}

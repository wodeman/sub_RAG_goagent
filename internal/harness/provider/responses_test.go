package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

const reasoningItem = `{"type":"reasoning","id":"rs","summary":[],"encrypted_content":"opaque"}`
const messageItem = `{"type":"message","id":"msg","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Hello","annotations":[]}]}`
const firstCallItem = `{"type":"function_call","id":"fc_a","call_id":"call_a","name":"get_document","arguments":"{\"id\":1}","status":"completed"}`
const secondCallItem = `{"type":"function_call","id":"fc_b","call_id":"call_b","name":"list_folder","arguments":"{}","status":"completed"}`

func responseSSE(events ...string) string {
	return "data: " + strings.Join(events, "\n\ndata: ") + "\n\n"
}

func completed(items ...string) string {
	return `{"type":"response.completed","response":{"status":"completed","output":[` + strings.Join(items, ",") + `],"usage":{"input_tokens":15}}}`
}

func TestResponsesStreamingAndExplicitReplay(t *testing.T) {
	requests := make(chan map[string]json.RawMessage, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("unexpected endpoint or authorization")
		}
		var req map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		requests <- req
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, responseSSE(
			`{"type":"response.output_item.added","output_index":0,"item":`+reasoningItem+`}`,
			`{"type":"response.output_text.delta","output_index":1,"item_id":"msg","content_index":0,"delta":"Hel"}`,
			`{"type":"response.function_call_arguments.delta","output_index":3,"item_id":"fc_b","delta":"{}"}`,
			`{"type":"response.function_call_arguments.delta","output_index":2,"item_id":"fc_a","delta":"{\"id\":"}`,
			`{"type":"response.output_text.delta","item_id":"msg","content_index":0,"delta":"lo"}`,
			`{"type":"response.function_call_arguments.delta","item_id":"fc_a","delta":"1}"}`,
			`{"type":"response.function_call_arguments.done","output_index":2,"item_id":"fc_a","arguments":"{\"id\":1}"}`,
			completed(reasoningItem, messageItem, firstCallItem, secondCallItem),
		))
	}))
	defer server.Close()
	adapter := ResponsesAdapter{Endpoint: server.URL + "/v1/responses", APIKey: "test", Model: "model"}
	req := Request{Messages: []Message{{Role: "system", Content: "instructions"}, {Role: "user", Content: "open"}}, MaxOutputTokens: 500,
		Tools: []Tool{{Name: "get_document", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	stream, err := adapter.Stream(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	first := <-requests
	if string(first["instructions"]) != `"instructions"` || string(first["max_output_tokens"]) != "500" ||
		string(first["store"]) != "false" || !strings.Contains(string(first["tools"]), `"strict":false`) {
		t.Fatalf("unexpected request %s", first)
	}
	var assistant Message
	assistant.Role = "assistant"
	var deltas strings.Builder
	for event := range stream {
		switch event.Kind {
		case TextDelta:
			deltas.WriteString(event.Text)
		case ToolCall:
			assistant.ToolCalls = append(assistant.ToolCalls, event.Call)
		case Done:
			assistant.Content, assistant.ResponseItems = event.Text, event.ResponseItems
		case Error:
			t.Fatal(event.Err)
		}
	}
	if assistant.Content != "Hello" || deltas.String() != "Hello" || len(assistant.ToolCalls) != 2 ||
		assistant.ToolCalls[0].ID != "call_a" || assistant.ToolCalls[1].ID != "call_b" {
		t.Fatalf("unexpected assistant %#v", assistant)
	}
	req.Messages = append(req.Messages, assistant, Message{Role: "tool", ToolCallID: "call_a", Content: "first"}, Message{Role: "tool", ToolCallID: "call_b", Content: "second"})
	stream, err = adapter.Stream(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	second := <-requests
	var input []json.RawMessage
	if err := json.Unmarshal(second["input"], &input); err != nil || len(input) != 7 || second["previous_response_id"] != nil {
		t.Fatalf("unexpected replay %s, %v", second["input"], err)
	}
	for i, original := range []string{reasoningItem, messageItem, firstCallItem, secondCallItem} {
		if string(input[i+1]) != original {
			t.Fatalf("replay changed or reordered item %d: %s", i, input[i+1])
		}
	}
	for i, original := range []string{`{"call_id":"call_a","output":"first","type":"function_call_output"}`, `{"call_id":"call_b","output":"second","type":"function_call_output"}`} {
		if string(input[i+5]) != original {
			t.Fatalf("incorrect tool output: %s", input[i+5])
		}
	}
	for event := range stream {
		if event.Kind == Error {
			t.Fatal(event.Err)
		}
	}
}

func TestResponsesRejectsPartialToolBatches(t *testing.T) {
	part := `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_a","delta":"{\"id\":"}`
	for _, test := range []struct {
		name   string
		events []string
	}{
		{"EOF", []string{part}},
		{"incomplete", []string{part, `{"type":"response.incomplete"}`}},
		{"missing delta suffix", []string{part, completed(firstCallItem)}},
		{"invalid JSON arguments", []string{completed(secondCallItem, strings.Replace(firstCallItem, `{\"id\":1}`, `{\"id\":`, 1))}},
		{"moved item", []string{part, completed(secondCallItem, firstCallItem)}},
		{"omitted item", []string{part, completed()}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var emitted []Kind
			err := parseResponsesStream(strings.NewReader(responseSSE(test.events...)), func(event StreamEvent) bool {
				emitted = append(emitted, event.Kind)
				return true
			})
			if err == nil || slices.Contains(emitted, ToolCall) || slices.Contains(emitted, Done) {
				t.Fatalf("partial batch escaped: %v, %v", emitted, err)
			}
		})
	}
}

func TestProviderFactory(t *testing.T) {
	for _, protocol := range []string{"", ChatCompletions} {
		if _, ok := New(protocol, "url", "key", "model").(ChatCompletionsAdapter); !ok {
			t.Fatalf("%q selected wrong adapter", protocol)
		}
	}
	if _, ok := New(Responses, "url", "key", "model").(ResponsesAdapter); !ok {
		t.Fatal("responses selected wrong adapter")
	}
}

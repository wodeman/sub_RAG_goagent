package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	ChatCompletions = "chat_completions"
	Responses       = "responses"
)

func New(protocol, endpoint, key, model string) LLMProvider {
	if protocol == Responses {
		return ResponsesAdapter{Endpoint: endpoint, APIKey: key, Model: model}
	}
	return ChatCompletionsAdapter{Endpoint: endpoint, APIKey: key, Model: model}
}

type ResponsesAdapter struct {
	Endpoint, APIKey, Model string
	Client                  *http.Client
}

var _ LLMProvider = ResponsesAdapter{}

func (a ResponsesAdapter) Stream(ctx context.Context, req Request) (<-chan StreamEvent, error) {
	endpoint, err := url.Parse(a.Endpoint)
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || a.Model == "" {
		return nil, errors.New("invalid Responses endpoint or model")
	}
	input := make([]any, 0, len(req.Messages))
	var instructions []string
	for _, msg := range req.Messages {
		switch {
		case msg.Role == "system" || msg.Role == "developer":
			instructions = append(instructions, msg.Content)
		case msg.Role == "tool":
			input = append(input, map[string]string{"type": "function_call_output", "call_id": msg.ToolCallID, "output": msg.Content})
		case msg.Role == "assistant" && len(msg.ResponseItems) > 0:
			for _, item := range msg.ResponseItems {
				input = append(input, item)
			}
		default:
			if msg.Content != "" || msg.Role != "assistant" {
				input = append(input, map[string]string{"role": msg.Role, "content": msg.Content})
			}
			for _, call := range msg.ToolCalls {
				input = append(input, map[string]string{"type": "function_call", "call_id": call.ID, "name": call.Function.Name, "arguments": call.Function.Arguments})
			}
		}
	}
	payload := map[string]any{"model": a.Model, "stream": true, "store": false, "input": input, "include": []string{"reasoning.encrypted_content"}}
	if len(instructions) > 0 {
		payload["instructions"] = strings.Join(instructions, "\n\n")
	}
	if req.MaxOutputTokens > 0 {
		payload["max_output_tokens"] = req.MaxOutputTokens
	}
	if len(req.Tools) > 0 {
		tools := make([]struct {
			Type   string `json:"type"`
			Strict bool   `json:"strict"`
			Tool
		}, len(req.Tools))
		for i, tool := range req.Tools {
			tools[i].Type, tools[i].Tool = "function", tool
		}
		payload["tools"] = tools
	}
	return streamHTTP(ctx, endpoint, a.APIKey, a.Client, payload, "Responses", parseResponsesStream)
}

type responseItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Role      string `json:"role"`
	Status    string `json:"status"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Content   []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
}

type responseTerminal struct {
	Status string             `json:"status"`
	Output *[]json.RawMessage `json:"output"`
	Usage  json.RawMessage    `json:"usage"`
}

type responseEvent struct {
	Type         string           `json:"type"`
	Index        *int             `json:"output_index"`
	ContentIndex *int             `json:"content_index"`
	ItemID       string           `json:"item_id"`
	Item         responseItem     `json:"item"`
	Delta        string           `json:"delta"`
	Arguments    *string          `json:"arguments"`
	Response     responseTerminal `json:"response"`
}

type responseFragments struct {
	callID, name string
	added        bool
	id, kind     string
	args         strings.Builder
	finalArgs    *string
	text         map[int]*strings.Builder
}

func parseResponsesStream(body io.Reader, emit func(StreamEvent) bool) error {
	const maxEvent = 8 << 20
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), maxEvent)
	items := make(map[int]*responseFragments)
	indexByID := make(map[string]int)
	var data strings.Builder
	var deltaBytes int
	for scanner.Scan() {
		line := scanner.Text()
		if raw, ok := strings.CutPrefix(line, "data:"); ok {
			if data.Len()+len(raw) >= maxEvent {
				return errors.New("Responses stream event exceeds size limit")
			}
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(raw, " "))
		}
		if line != "" || data.Len() == 0 {
			continue
		}
		var event responseEvent
		err := json.Unmarshal([]byte(data.String()), &event)
		data.Reset()
		if err != nil || event.Type == "" {
			return errors.New("invalid Responses stream event")
		}
		var kind, id string
		switch event.Type {
		case "response.completed":
			return finishResponses(event.Response, items, emit)
		case "error", "response.failed", "response.incomplete", "response.cancelled":
			return errors.New("Responses stream failed or was incomplete")
		case "response.output_item.added", "response.output_item.done":
			kind, id = event.Item.Type, event.Item.ID
		case "response.output_text.delta", "response.refusal.delta":
			kind, id = "message", event.ItemID
		case "response.function_call_arguments.delta", "response.function_call_arguments.done":
			kind, id = "function_call", event.ItemID
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			kind, id = "reasoning", event.ItemID
		default:
			continue
		}
		index, found := indexByID[id]
		if event.Index != nil {
			if found && index != *event.Index {
				return errors.New("Responses item moved to a different output index")
			}
			index, found = *event.Index, true
		}
		if !found || index < 0 || index >= 256 || id == "" || kind == "" {
			return errors.New("invalid Responses item identity")
		}
		item := items[index]
		if item == nil {
			item = &responseFragments{id: id, kind: kind}
			items[index], indexByID[id] = item, index
		} else if item.id != id || item.kind != kind {
			return errors.New("Responses items disagree at the same output index")
		}
		deltaBytes += len(event.Delta)
		if deltaBytes > maxEvent {
			return errors.New("Responses stream output exceeds size limit")
		}
		if kind == "function_call" && (event.Type == "response.output_item.added" || event.Type == "response.output_item.done") {
			if (item.callID != "" && item.callID != event.Item.CallID) || (item.name != "" && item.name != event.Item.Name) {
				return errors.New("Responses changed function call identity")
			}
			item.callID, item.name = event.Item.CallID, event.Item.Name
		}
		switch event.Type {
		case "response.output_item.added":
			if item.added || item.args.Len() > 0 {
				return errors.New("Responses output item added out of order")
			}
			item.added = true
			if kind == "function_call" {
				item.args.WriteString(event.Item.Arguments)
			}
		case "response.output_text.delta", "response.refusal.delta":
			part := 0
			if event.ContentIndex != nil {
				part = *event.ContentIndex
			}
			if part < 0 || part >= 256 {
				return errors.New("invalid Responses text content index")
			}
			if item.text == nil {
				item.text = make(map[int]*strings.Builder)
			}
			if item.text[part] == nil {
				item.text[part] = new(strings.Builder)
			}
			item.text[part].WriteString(event.Delta)
			// Display deltas in arrival order. Done carries the canonical item order.
			if !emit(StreamEvent{Kind: TextDelta, Text: event.Delta}) {
				return nil
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if !emit(StreamEvent{Kind: TextDelta, ReasoningContent: event.Delta}) {
				return nil
			}
		case "response.function_call_arguments.delta":
			item.args.WriteString(event.Delta)
		case "response.function_call_arguments.done":
			if event.Arguments == nil || (item.finalArgs != nil && *item.finalArgs != *event.Arguments) {
				return errors.New("invalid Responses final tool arguments")
			}
			item.finalArgs = event.Arguments
		case "response.output_item.done":
			if kind == "function_call" {
				if item.finalArgs != nil && *item.finalArgs != event.Item.Arguments {
					return errors.New("Responses final tool arguments disagree")
				}
				item.finalArgs = &event.Item.Arguments
			}
		}
	}
	return errors.New("Responses stream ended without response.completed")
}

func finishResponses(response responseTerminal, fragments map[int]*responseFragments, emit func(StreamEvent) bool) error {
	if response.Status != "completed" || response.Output == nil {
		return errors.New("invalid Responses completion")
	}
	output := *response.Output
	if len(output) > 256 {
		return errors.New("too many Responses output items")
	}
	for index := range fragments {
		if index >= len(output) {
			return errors.New("Responses completion omitted a streamed output item")
		}
	}
	var text strings.Builder
	var calls []Call
	ids, callIDs := make(map[string]bool), make(map[string]bool)
	for index, raw := range output {
		var item responseItem
		if json.Unmarshal(raw, &item) != nil || item.ID == "" || ids[item.ID] || (item.Status != "" && item.Status != "completed") {
			return errors.New("invalid Responses final output item")
		}
		ids[item.ID] = true
		part := fragments[index]
		if part != nil && (part.id != item.ID || part.kind != item.Type) {
			return errors.New("Responses completion changed a streamed item's identity")
		}
		switch item.Type {
		case "message":
			if item.Role != "assistant" || (part != nil && len(part.text) > len(item.Content)) {
				return errors.New("invalid Responses assistant message")
			}
			for i, content := range item.Content {
				value := content.Text
				if content.Type == "refusal" {
					value = content.Refusal
				} else if content.Type != "output_text" {
					return errors.New("unknown Responses output content")
				}
				if part != nil && part.text[i] != nil {
					if part.text[i].String() != value {
						return errors.New("Responses completion text disagrees with deltas")
					}
				} else if value != "" && !emit(StreamEvent{Kind: TextDelta, Text: value}) {
					return nil
				}
				text.WriteString(value)
			}
			if part != nil {
				for i := range part.text {
					if i >= len(item.Content) {
						return errors.New("Responses completion omitted a streamed content part")
					}
				}
			}
		case "reasoning":
			// The raw item carries the provider's opaque reasoning for replay.
		case "function_call":
			var args map[string]json.RawMessage
			if strings.TrimSpace(item.CallID) == "" || callIDs[item.CallID] || strings.TrimSpace(item.Name) == "" ||
				json.Unmarshal([]byte(item.Arguments), &args) != nil || args == nil ||
				(part != nil && ((part.args.Len() > 0 && part.args.String() != item.Arguments) ||
					(part.finalArgs != nil && *part.finalArgs != item.Arguments) ||
					(part.callID != "" && part.callID != item.CallID) || (part.name != "" && part.name != item.Name))) {
				return errors.New("invalid or truncated Responses tool arguments")
			}
			callIDs[item.CallID] = true
			call := Call{ID: item.CallID, Type: "function"}
			call.Function.Name, call.Function.Arguments = item.Name, item.Arguments
			calls = append(calls, call)
		default:
			return errors.New("unsupported Responses output item type")
		}
	}
	for _, call := range calls {
		if !emit(StreamEvent{Kind: ToolCall, Call: call}) {
			return nil
		}
	}
	if len(response.Usage) > 0 && string(response.Usage) != "null" && !emit(StreamEvent{Kind: Usage, Usage: response.Usage}) {
		return nil
	}
	emit(StreamEvent{Kind: Done, Text: text.String(), ResponseItems: output})
	return nil
}

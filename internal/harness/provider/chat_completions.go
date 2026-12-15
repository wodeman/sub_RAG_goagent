package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
)

type ChatCompletionsAdapter struct {
	Endpoint, APIKey, Model string
	Client                  *http.Client
}

var _ LLMProvider = ChatCompletionsAdapter{}

var chatClient = &http.Client{
	Timeout:       3 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (a ChatCompletionsAdapter) Stream(ctx context.Context, req Request) (<-chan StreamEvent, error) {
	if a.Endpoint == "" || a.Model == "" {
		return nil, errors.New("Chat Completions endpoint and model are required")
	}
	tools := make([]struct {
		Type     string `json:"type"`
		Function Tool   `json:"function"`
	}, len(req.Tools))
	for i, tool := range req.Tools {
		tools[i].Type, tools[i].Function = "function", tool
	}
	endpoint, err := url.Parse(a.Endpoint)
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || (endpoint.Scheme != "https" && endpoint.Scheme != "http") {
		return nil, errors.New("invalid Chat Completions endpoint")
	}
	messages := slices.Clone(req.Messages)
	for i := range messages {
		messages[i].ResponseItems, messages[i].MemoryRefs = nil, nil
	}
	payload := map[string]any{"model": a.Model, "messages": messages, "stream": true}
	if req.MaxOutputTokens > 0 {
		key := "max_tokens"
		if strings.EqualFold(endpoint.Hostname(), "api.openai.com") {
			key = "max_completion_tokens"
		}
		payload[key] = req.MaxOutputTokens
	}
	// OpenAI requires opting in. Compatible servers may emit usage by default.
	if strings.EqualFold(endpoint.Hostname(), "api.openai.com") {
		payload["stream_options"] = map[string]bool{"include_usage": true}
	}
	if len(tools) != 0 {
		payload["tools"] = tools
	}
	return streamHTTP(ctx, endpoint, a.APIKey, a.Client, payload, "Chat Completions", parseChatStream)
}

func streamHTTP(ctx context.Context, endpoint *url.URL, key string, client *http.Client, payload any, protocol string,
	parse func(io.Reader, func(StreamEvent) bool) error) (<-chan StreamEvent, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("invalid %s endpoint", protocol)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "text/event-stream")
	if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	if client == nil {
		client = chatClient
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%s request failed", protocol)
	}
	if response.StatusCode/100 != 2 || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		response.Body.Close()
		return nil, fmt.Errorf("%s did not return an SSE stream (HTTP %d)", protocol, response.StatusCode)
	}
	out := make(chan StreamEvent, 16)
	go func() {
		defer close(out)
		defer response.Body.Close()
		emit := func(event StreamEvent) bool {
			select {
			case out <- event:
				return true
			case <-ctx.Done():
				return false
			}
		}
		if err := parse(response.Body, emit); err != nil {
			emit(StreamEvent{Kind: Error, Err: err})
		}
	}()
	return out, nil
}

type chatChunk struct {
	Error   json.RawMessage `json:"error"`
	Usage   json.RawMessage `json:"usage"`
	Choices []struct {
		Index  int    `json:"index"`
		Finish string `json:"finish_reason"`
		Delta  struct {
			Text      string `json:"content"`
			Reasoning string `json:"reasoning_content"`
			Tools     []struct {
				Index *int `json:"index"`
				Call
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
}

func parseChatStream(body io.Reader, emit func(StreamEvent) bool) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	calls := make(map[int]*Call)
	var data strings.Builder
	var finish string
	var done bool
	for scanner.Scan() {
		line := scanner.Text()
		if raw, ok := strings.CutPrefix(line, "data:"); ok {
			if data.Len()+len(raw) > 2<<20 {
				return errors.New("Chat Completions event is too large")
			}
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(raw, " "))
		}
		if line != "" || data.Len() == 0 {
			continue
		}
		raw := data.String()
		data.Reset()
		if raw == "[DONE]" {
			done = true
			break
		}
		var chunk chatChunk
		if json.Unmarshal([]byte(raw), &chunk) != nil || (len(chunk.Error) != 0 && string(chunk.Error) != "null") {
			return errors.New("invalid or failed Chat Completions stream event")
		}
		for _, choice := range chunk.Choices {
			if choice.Index != 0 {
				continue
			}
			delta := choice.Delta
			if finish != "" && (delta.Text != "" || delta.Reasoning != "" || len(delta.Tools) > 0 || choice.Finish != "") {
				return errors.New("Chat Completions returned output after finish_reason")
			}
			if delta.Text != "" || delta.Reasoning != "" {
				if !emit(StreamEvent{Kind: TextDelta, Text: delta.Text, ReasoningContent: delta.Reasoning}) {
					return nil
				}
			}
			for _, fragment := range delta.Tools {
				if fragment.Index == nil || *fragment.Index < 0 || *fragment.Index >= 128 ||
					(fragment.Type != "" && fragment.Type != "function") {
					return errors.New("invalid Chat Completions tool call index or type")
				}
				call := calls[*fragment.Index]
				if call == nil {
					call = &Call{Type: "function"}
					calls[*fragment.Index] = call
				}
				call.ID += fragment.ID
				call.Function.Name += fragment.Function.Name
				call.Function.Arguments += fragment.Function.Arguments
				if len(call.ID) > 128 || len(call.Function.Name) > 128 || len(call.Function.Arguments) > 2<<20 {
					return errors.New("Chat Completions tool call exceeds size limit")
				}
			}
			if choice.Finish != "" {
				finish = choice.Finish
			}
		}
		if len(chunk.Usage) > 0 && string(chunk.Usage) != "null" {
			if !emit(StreamEvent{Kind: Usage, Usage: chunk.Usage}) {
				return nil
			}
		}
	}
	if scanner.Err() != nil || data.Len() != 0 || (!done && finish == "") {
		return errors.New("Chat Completions stream ended without a complete terminal event")
	}
	if finish != "" && finish != "stop" && finish != "tool_calls" {
		return errors.New("Chat Completions stream ended with an unsuccessful finish reason")
	}
	if (finish == "tool_calls" && len(calls) == 0) || (finish == "stop" && len(calls) != 0) {
		return errors.New("Chat Completions finish reason does not match tool calls")
	}
	indexes := make([]int, 0, len(calls))
	ids := make(map[string]bool, len(calls))
	for index, call := range calls {
		var args map[string]json.RawMessage
		if strings.TrimSpace(call.ID) == "" || ids[call.ID] || strings.TrimSpace(call.Function.Name) == "" ||
			json.Unmarshal([]byte(call.Function.Arguments), &args) != nil || args == nil {
			return errors.New("Chat Completions returned an incomplete or invalid tool call")
		}
		ids[call.ID] = true
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		if !emit(StreamEvent{Kind: ToolCall, Call: *calls[index]}) {
			return nil
		}
	}
	emit(StreamEvent{Kind: Done})
	return nil
}

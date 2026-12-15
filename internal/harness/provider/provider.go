package provider

import (
	"context"
	"encoding/json"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
)

type LLMProvider interface {
	Stream(context.Context, Request) (<-chan StreamEvent, error)
}

type Request struct {
	Messages        []Message
	Tools           []Tool
	MaxOutputTokens int
}

type Message struct {
	Role             string            `json:"role"`
	Content          string            `json:"content"`
	ReasoningContent string            `json:"reasoning_content,omitempty"`
	ToolCalls        []Call            `json:"tool_calls,omitempty"`
	ResponseItems    []json.RawMessage `json:"response_items,omitempty"`
	MemoryRefs       []store.MemoryRef `json:"memory_refs,omitempty"`
	ToolCallID       string            `json:"tool_call_id,omitempty"`
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type Call struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type Kind int

const (
	TextDelta Kind = iota
	ToolCall
	Usage
	Done
	Error
)

type StreamEvent struct {
	Kind             Kind
	Text             string
	ReasoningContent string
	Call             Call
	ResponseItems    []json.RawMessage
	Usage            json.RawMessage
	Err              error
}

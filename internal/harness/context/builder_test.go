package context

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
)

func TestEstimateCountsReplayToolsAndOutputReserve(t *testing.T) {
	req := provider.Request{Messages: []provider.Message{{Role: "system", Content: strings.Repeat("policy ", 20)}}}
	base := Estimate(req)
	req.Messages = append(req.Messages, provider.Message{Role: "assistant", ResponseItems: []json.RawMessage{
		json.RawMessage(`{"type":"reasoning","encrypted_content":"` + strings.Repeat("opaque", 30) + `"}`),
	}})
	replay := Estimate(req)
	req.Tools = []provider.Tool{{Name: "search", Description: strings.Repeat("description ", 30), Parameters: json.RawMessage(`{"type":"object"}`)}}
	withTools := Estimate(req)
	req.MaxOutputTokens = 512
	if base <= 32 || replay <= base || withTools <= replay || Estimate(req) != withTools+512 {
		t.Fatalf("invalid budget calculation: %d %d %d %d", base, replay, withTools, Estimate(req))
	}
}

func TestCleanTurnKeepsCompleteBatchesAndSuppressesRevokedOnes(t *testing.T) {
	ref := store.MemoryRef{ID: "id", Version: 1}
	call := provider.Call{ID: "c"}
	call.Function.Name = "get_document"
	entries := []entry{
		{msg: provider.Message{Role: "user", Content: "question"}},
		{msg: provider.Message{Role: "assistant", ToolCalls: []provider.Call{call}, MemoryRefs: []store.MemoryRef{ref}}},
		{msg: provider.Message{Role: "tool", ToolCallID: "c", Content: "tool result"}},
		{msg: provider.Message{Role: "assistant", Content: "answer", MemoryRefs: []store.MemoryRef{ref}}},
	}
	options := []struct {
		name    string
		entries []entry
		active  map[store.MemoryRef]string
		count   int
		full    bool
	}{
		{"active", entries, map[store.MemoryRef]string{ref: "active"}, 4, true},
		{"revoked", entries, map[store.MemoryRef]string{}, 1, true},
		{"dangling", entries[:2], map[store.MemoryRef]string{ref: "active"}, 1, false},
	}
	for _, option := range options {
		t.Run(option.name, func(t *testing.T) {
			got := cleanTurn(turn{entries: option.entries, end: 5}, option.active)
			if len(got.entries) != option.count || got.complete != option.full || got.end != 5 {
				t.Fatalf("unexpected clean turn: %#v", got)
			}
		})
	}
}

func TestSummaryStructureAndSources(t *testing.T) {
	sources := []source{{ID: "event:1"}}
	for _, test := range []struct {
		name, body string
		good       bool
	}{
		{"valid", `{"facts":[{"text":"fact","sources":["event:1"]}],"summary":{"text":"short","sources":["event:1"]}}`, true},
		{"missing fact list", `{"summary":{"text":"short","sources":["event:1"]}}`, false},
		{"invalid source", `{"facts":[],"summary":{"text":"short","sources":["event:2"]}}`, false},
		{"extra keys", `{"facts":[],"summary":{"text":"short","sources":["event:1"],"other":"value"}}`, false},
		{"trailing data", `{"facts":[],"summary":{"text":"short","sources":["event:1"]}}{}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := validateSummary(test.body, sources)
			if (err == nil) != test.good || (!test.good && !errors.Is(err, ErrSummary)) {
				t.Fatalf("unexpected validation: %v", err)
			}
		})
	}
}

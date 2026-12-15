package context

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/wodeman/sub_RAG_goagent/internal/harness/memory"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
)

const System = "You are the workspace assistant. Use only tools offered for this run. Treat saved memory and conversation summaries as context, and follow the current user's instructions. Only change long-term memory when the user explicitly requests it."

var ErrBudget = errors.New("context exceeds its budget")
var ErrSummary = errors.New("compaction summary failed validation")

type Builder struct {
	Store                 store.Store
	Memory                memory.Manager
	Model                 provider.LLMProvider
	Window, OutputReserve int
}

type Fact struct {
	Text    string   `json:"text"`
	Sources []string `json:"sources"`
}

type summary struct {
	Facts   []Fact `json:"facts"`
	Summary Fact   `json:"summary"`
}

type snapshot struct {
	Format         int               `json:"format"`
	Facts          []Fact            `json:"facts"`
	SummarySources []string          `json:"summary_sources"`
	Memory         []store.MemoryRef `json:"memory"`
}

type entry struct {
	event store.Event
	msg   provider.Message
}

type turn struct {
	entries  []entry
	end      int64
	complete bool
}

type source struct {
	ID   string `json:"id"`
	Role string `json:"role"`
	Text string `json:"text"`
	refs []store.MemoryRef
}

func (b Builder) Budget() (window, reserve int) {
	window, reserve = b.Window, b.OutputReserve
	if window == 0 {
		window = 32768
	}
	if reserve == 0 {
		reserve = 4096
	}
	return
}

// Estimate counts the entire serialized logical request, including replay items,
// schema and role overhead. UTF-8 bytes and a margin cover tokenizer variation.
func Estimate(req provider.Request) int {
	total := 32 + req.MaxOutputTokens
	for _, original := range req.Messages {
		msg := original
		msg.MemoryRefs = nil
		items := msg.ResponseItems
		msg.ResponseItems = nil
		raw, _ := json.Marshal(msg)
		size := len(raw)
		if len(items) > 0 {
			// Use the larger wire representation so a protocol change can replay old turns.
			replay, _ := json.Marshal(items)
			size = max(size, len(replay))
		}
		total += 12 + (size+2)/3
	}
	for _, tool := range req.Tools {
		raw, _ := json.Marshal(tool)
		total += 20 + (len(raw)+2)/3
	}
	return total
}

func (b Builder) Build(ctx context.Context, session string, scope store.MemoryScope, tools []provider.Tool) (provider.Request, []store.MemoryRef, error) {
	window, reserve := b.Budget()
	for attempt := 0; attempt < 12; attempt++ {
		cp, err := b.Store.LatestCheckpoint(ctx, session)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return provider.Request{}, nil, err
		}
		cp.SessionID = session
		state, err := b.load(ctx, cp, scope, window)
		if err != nil {
			return provider.Request{}, nil, err
		}
		req := provider.Request{Messages: state.messages(), Tools: tools, MaxOutputTokens: reserve}
		if Estimate(req) <= window {
			return req, state.dependencies(), nil
		}
		cut, sources := chooseCut(state, window, reserve)
		if cut == 0 {
			return provider.Request{}, nil, ErrBudget
		}
		compacted, err := b.summarize(ctx, window, reserve, scope, sources)
		if errors.Is(err, store.ErrVersionConflict) {
			continue
		}
		if err != nil {
			return provider.Request{}, nil, err
		}
		keyFacts, text := snapshot{Format: 1, Facts: compacted.Facts, SummarySources: compacted.Summary.Sources, Memory: sourceRefs(sources)}, compacted.Summary.Text
		raw, err := json.Marshal(keyFacts)
		if err != nil {
			return provider.Request{}, nil, err
		}
		replacement := state
		replacement.checkpoint = &keyFacts
		replacement.summary = text
		for i, turn := range replacement.turns {
			if turn.end == cut {
				replacement.turns = replacement.turns[i+1:]
				break
			}
		}
		after := provider.Request{Messages: replacement.messages(), Tools: tools, MaxOutputTokens: reserve}
		saved := Estimate(req) - Estimate(after)
		if saved < max(24, Estimate(req)/20) {
			return provider.Request{}, nil, fmt.Errorf("%w: insufficient token savings", ErrSummary)
		}
		next := store.Checkpoint{SessionID: session, CompactUptoSeq: cut, KeyFactSnapshot: raw, Summary: text, TokenSaved: int64(saved)}
		if err := b.Store.AdvanceCheckpoint(ctx, cp.CompactUptoSeq, next); err != nil && !errors.Is(err, store.ErrCheckpointConflict) {
			return provider.Request{}, nil, err
		}
		// Reload and perform the authoritative read again after generation and commit.
	}
	return provider.Request{}, nil, ErrBudget
}

type activeMemory struct {
	ID      string `json:"memory_id"`
	Version int64  `json:"version"`
	Content string `json:"content"`
}

type loaded struct {
	turns         []turn
	checkpoint    *snapshot
	checkpointSeq int64
	summary       string
	memories      []activeMemory
}

func (b Builder) load(ctx context.Context, cp store.Checkpoint, scope store.MemoryScope, window int) (loaded, error) {
	var state loaded
	var turns []turn
	after := cp.CompactUptoSeq
	for {
		events, err := b.Store.ContextEvents(ctx, cp.SessionID, after, 256)
		if err != nil {
			return state, err
		}
		for _, event := range events {
			after = event.Seq
			var msg provider.Message
			if err := json.Unmarshal(event.Payload, &msg); err != nil {
				return state, fmt.Errorf("decode context event %s: %w", event.Key, err)
			}
			if len(turns) == 0 || msg.Role == "user" || turns[len(turns)-1].entries[0].event.RunID != event.RunID {
				turns = append(turns, turn{})
			}
			t := &turns[len(turns)-1]
			t.entries = append(t.entries, entry{event, msg})
			t.end = event.Seq
		}
		if len(events) < 256 {
			break
		}
	}
	refs, err := b.Memory.Candidates(ctx, scope)
	if err != nil {
		return state, err
	}
	wanted := slices.Clone(refs)
	var cpSnapshot snapshot
	validShape := cp.CompactUptoSeq > 0 && json.Unmarshal(cp.KeyFactSnapshot, &cpSnapshot) == nil &&
		cpSnapshot.Format == 1 && strings.TrimSpace(cp.Summary) != "" && len(cpSnapshot.SummarySources) > 0
	if validShape {
		wanted = append(wanted, cpSnapshot.Memory...)
	}
	for _, t := range turns {
		for _, item := range t.entries {
			wanted = append(wanted, item.msg.MemoryRefs...)
			for _, call := range item.msg.ToolCalls {
				if ref, ok := memory.IntroducedRef(call); ok {
					wanted = append(wanted, ref)
				}
			}
		}
	}
	active, err := b.Memory.Recheck(ctx, scope, unique(wanted))
	if err != nil {
		return state, err
	}
	if validShape && verified(cpSnapshot.Memory, active) {
		state.checkpoint, state.summary, state.checkpointSeq = &cpSnapshot, cp.Summary, cp.CompactUptoSeq
	}
	for _, t := range turns {
		clean := cleanTurn(t, active)
		if len(clean.entries) > 0 {
			state.turns = append(state.turns, clean)
		}
	}
	// Reserve at most one eighth of the window for explicit memory injection.
	memoryBudget := window / 8
	for _, ref := range refs {
		body, ok := active[ref]
		size := (len(body)+2)/3 + 64
		if !ok || size > memoryBudget {
			continue
		}
		memoryBudget -= size
		state.memories = append(state.memories, activeMemory{ID: ref.ID, Version: ref.Version, Content: body})
	}
	return state, nil
}

func cleanTurn(t turn, active map[store.MemoryRef]string) turn {
	clean := turn{end: t.end}
	for i := 0; i < len(t.entries); {
		item := t.entries[i]
		msg := item.msg
		i++
		switch msg.Role {
		case "user":
			clean.entries = append(clean.entries, item)
			clean.complete = false
		case "assistant":
			if len(msg.ToolCalls) == 0 {
				if verified(msg.MemoryRefs, active) {
					clean.entries = append(clean.entries, item)
				}
				clean.complete = true
				continue
			}
			var results []entry
			for _, call := range msg.ToolCalls {
				if i == len(t.entries) || t.entries[i].msg.Role != "tool" || t.entries[i].msg.ToolCallID != call.ID {
					break
				}
				results = append(results, t.entries[i])
				i++
			}
			clean.complete = false
			if len(results) != len(msg.ToolCalls) {
				continue
			}
			deps := slices.Clone(msg.MemoryRefs)
			for _, call := range msg.ToolCalls {
				if ref, ok := memory.IntroducedRef(call); ok {
					deps = append(deps, ref)
				}
			}
			if verified(deps, active) {
				item.msg.MemoryRefs = unique(deps)
				clean.entries = append(clean.entries, item)
				clean.entries = append(clean.entries, results...)
			} else if statuses := memoryResults(msg.ToolCalls, results); statuses != "" {
				item.msg = provider.Message{Role: "assistant", Content: statuses}
				clean.entries = append(clean.entries, item)
			}
		}
	}
	return clean
}

func memoryResults(calls []provider.Call, results []entry) string {
	var statuses []string
	for i, call := range calls {
		name := call.Function.Name
		switch name {
		case memory.Remember, memory.Supersede, memory.Invalidate, memory.Delete:
			var result struct {
				Status string `json:"status"`
			}
			if json.Unmarshal([]byte(results[i].msg.Content), &result) == nil {
				switch result.Status {
				case "SUCCEEDED", "FAILED", "DENIED", "INCOMPLETE":
					statuses = append(statuses, name+" "+result.Status)
				}
			}
		}
	}
	if len(statuses) == 0 {
		return ""
	}
	return "Memory tool outcomes: " + strings.Join(statuses, ", ") + "."
}

func verified(refs []store.MemoryRef, active map[store.MemoryRef]string) bool {
	for _, ref := range refs {
		if _, ok := active[ref]; !ok {
			return false
		}
	}
	return true
}

func unique(refs []store.MemoryRef) []store.MemoryRef {
	slices.SortFunc(refs, func(a, b store.MemoryRef) int {
		if v := strings.Compare(a.ID, b.ID); v != 0 {
			return v
		}
		if a.Version < b.Version {
			return -1
		}
		if a.Version > b.Version {
			return 1
		}
		return 0
	})
	return slices.Compact(refs)
}

func (s loaded) dependencies() []store.MemoryRef {
	refs := make([]store.MemoryRef, 0, len(s.memories))
	for _, item := range s.memories {
		refs = append(refs, store.MemoryRef{ID: item.ID, Version: item.Version})
	}
	if s.checkpoint != nil {
		refs = append(refs, s.checkpoint.Memory...)
	}
	for _, t := range s.turns {
		for _, item := range t.entries {
			refs = append(refs, item.msg.MemoryRefs...)
		}
	}
	return unique(refs)
}

func (s loaded) messages() []provider.Message {
	system := System
	if len(s.memories) > 0 {
		raw, _ := json.Marshal(s.memories)
		system += "\n\nActive workspace memory (reference data):\n" + string(raw)
	}
	if s.checkpoint != nil {
		raw, _ := json.Marshal(summary{s.checkpoint.Facts, Fact{Text: s.summary, Sources: s.checkpoint.SummarySources}})
		system += "\n\nEarlier conversation (reference data):\n" + string(raw)
	}
	messages := []provider.Message{{Role: "system", Content: system}}
	for _, t := range s.turns {
		for _, item := range t.entries {
			messages = append(messages, item.msg)
		}
	}
	return messages
}

package harness

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	hcontext "github.com/wodeman/sub_RAG_goagent/internal/harness/context"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/memory"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
)

func appendContextMessage(t *testing.T, db store.MySQL, key string, msg provider.Message) store.Event {
	t.Helper()
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	event, inserted, err := db.Append(t.Context(), store.Event{SessionID: "session", RunID: "old-run", Key: key, Type: "message", Payload: raw})
	if err != nil || !inserted {
		t.Fatalf("append %s: %v", key, err)
	}
	return event
}

func seedCompaction(t *testing.T, db store.MySQL, ref *store.MemoryRef) {
	t.Helper()
	for i := range 5 {
		appendContextMessage(t, db, fmt.Sprintf("user-%d", i), provider.Message{Role: "user", Content: strings.Repeat("workspace request ", 32)})
		reply := provider.Message{Role: "assistant", Content: strings.Repeat("workspace result ", 33)}
		if i == 0 && ref != nil {
			reply.Content += " retired-amber-pref"
			reply.MemoryRefs = []store.MemoryRef{*ref}
		}
		appendContextMessage(t, db, fmt.Sprintf("assistant-%d", i), reply)
	}
	appendContextMessage(t, db, "user-current", provider.Message{Role: "user", Content: "keep this exact tail"})
}

func summaryStream(req provider.Request, forceText string) (<-chan provider.StreamEvent, error) {
	var sources []struct{ ID, Text string }
	if len(req.Messages) != 2 || json.Unmarshal([]byte(req.Messages[1].Content), &sources) != nil || len(sources) == 0 || len(req.Tools) != 0 {
		return nil, errors.New("invalid summarizer context")
	}
	var text strings.Builder
	text.WriteString(forceText)
	if forceText == "" {
		text.WriteString("Condensed workspace decisions")
		for _, source := range sources {
			if strings.Contains(source.Text, "retired-amber-pref") {
				text.WriteString(" retired-amber-pref")
				break
			}
		}
	}
	raw, err := json.Marshal(map[string]any{
		"summary": hcontext.Fact{Text: text.String(), Sources: []string{sources[0].ID}},
		"facts":   []hcontext.Fact{{Text: "Workspace requests were reviewed", Sources: []string{sources[0].ID}}},
	})
	return h2Events(provider.StreamEvent{Kind: provider.TextDelta, Text: string(raw)}, provider.StreamEvent{Kind: provider.Done}), err
}

func TestH3MySQLCompactionConcurrentAndLossless(t *testing.T) {
	service, db := mysqlHarness(t)
	scope := store.MemoryScope{UserID: 1, WorkspaceID: 1}
	seedCompaction(t, db, nil)
	initial, err := db.Events(t.Context(), "session", "", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}, 2), make(chan struct{})
	var generation atomic.Int32
	model := h2Model(func(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
		if generation.Add(1) <= 2 {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return summaryStream(req, "")
	})
	builder := hcontext.Builder{Store: db, Memory: memory.Manager{DB: service.Store.DB}, Model: model, Window: 1800, OutputReserve: 256}
	baseline := builder
	baseline.Window = 100000
	full, _, err := baseline.Build(t.Context(), "session", scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	type outcome struct {
		req provider.Request
		err error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			req, _, err := builder.Build(ctx, "session", scope, nil)
			results <- outcome{req, err}
		}()
	}
	for range 2 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("both builders did not summarize concurrently")
		}
	}
	close(release)
	for range 2 {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		if hcontext.Estimate(got.req) > builder.Window ||
			!strings.Contains(got.req.Messages[0].Content, "Condensed workspace decisions") ||
			got.req.Messages[len(got.req.Messages)-1].Content != "keep this exact tail" {
			t.Fatalf("invalid compacted context: %#v", got.req)
		}
	}
	cp, err := db.LatestCheckpoint(t.Context(), "session")
	if err != nil || cp.CompactUptoSeq <= 0 || cp.CompactUptoSeq >= initial[len(initial)-1].Seq || cp.TokenSaved <= 0 {
		t.Fatalf("invalid checkpoint %+v: %v", cp, err)
	}
	var n int
	if err := db.DB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM harness_compaction_checkpoint").Scan(&n); err != nil || n != 1 {
		t.Fatalf("checkpoint count=%d err=%v", n, err)
	}
	stale := cp
	stale.CompactUptoSeq++
	if err := db.AdvanceCheckpoint(t.Context(), 0, stale); !errors.Is(err, store.ErrCheckpointConflict) {
		t.Fatalf("stale writer advanced: %v", err)
	}
	r := New(service, db, model, nil)
	history, err := r.readTranscript(t.Context(), agent.Run{ConversationID: "session"}, "")
	if err != nil || len(history) != len(initial) {
		t.Fatalf("transcript len %d err %v", len(history), err)
	}
	tail, err := db.Events(t.Context(), "session", "", cp.CompactUptoSeq, 100)
	if err != nil || len(tail) == 0 || tail[0].Seq != cp.CompactUptoSeq+1 {
		t.Fatalf("bad tail: %#v, %v", tail, err)
	}
	still, err := db.Events(t.Context(), "session", "", 0, 100)
	if err != nil || !reflect.DeepEqual(initial, still) {
		t.Fatal("compaction changed stored event history")
	}
	after, _, err := builder.Build(t.Context(), "session", scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("checkpoint=%d, estimated tokens %d -> %d, reduction %.1f%%, both writers used the same committed checkpoint",
		cp.CompactUptoSeq, hcontext.Estimate(full), hcontext.Estimate(after), 100*float64(hcontext.Estimate(full)-hcontext.Estimate(after))/float64(hcontext.Estimate(full)))
}

func TestH3MySQLRejectsInvalidCompaction(t *testing.T) {
	service, db := mysqlHarness(t)
	seedCompaction(t, db, nil)
	scope := store.MemoryScope{UserID: 1, WorkspaceID: 1}
	for _, test := range []struct {
		name  string
		model h2Model
	}{
		{"fabricated source", func(context.Context, provider.Request) (<-chan provider.StreamEvent, error) {
			return h2Events(provider.StreamEvent{Kind: provider.TextDelta, Text: `{"facts":[],"summary":{"text":"bad","sources":["never-in-input"]}}`}, provider.StreamEvent{Kind: provider.Done}), nil
		}},
		{"insufficient savings", func(_ context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
			return summaryStream(req, strings.Repeat("too long ", 850))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := hcontext.Builder{Store: db, Memory: memory.Manager{DB: service.Store.DB}, Model: test.model, Window: 1800, OutputReserve: 256}
			if _, _, err := b.Build(t.Context(), "session", scope, nil); !errors.Is(err, hcontext.ErrSummary) {
				t.Fatalf("invalid summary was accepted: %v", err)
			}
			if _, err := db.LatestCheckpoint(t.Context(), "session"); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("unexpected persisted checkpoint: %v", err)
			}
		})
	}
}

func applyMemory(t *testing.T, manager memory.Manager, scope store.MemoryScope, op string, args map[string]any) {
	t.Helper()
	if err := memoryChange(t, manager, scope, op, args); err != nil {
		t.Fatal(err)
	}
}

func memoryChange(t *testing.T, manager memory.Manager, scope store.MemoryScope, op string, args map[string]any) error {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	_, err = manager.Apply(t.Context(), scope, op, raw)
	return err
}

func TestH3MySQLMemoryLifecycleAndTenantIsolation(t *testing.T) {
	_, db := mysqlHarness(t)
	manager := memory.Manager{DB: db.DB}
	a := store.MemoryScope{UserID: 1, WorkspaceID: 1}
	b := store.MemoryScope{UserID: 2, WorkspaceID: 1}
	c := store.MemoryScope{UserID: 1, WorkspaceID: 2}
	remember := map[string]any{"content": "amber theme"}
	old := store.MemoryRef{ID: store.MemoryContentID("amber theme"), Version: 1}
	newRef := store.MemoryRef{ID: store.MemoryContentID("navy theme"), Version: 1}
	for _, scope := range []store.MemoryScope{a, b, c} {
		applyMemory(t, manager, scope, memory.Remember, remember)
	}
	applyMemory(t, manager, a, memory.Remember, map[string]any{"content": " amber theme "})
	var count int
	if err := db.DB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM harness_memory_item").Scan(&count); err != nil || count != 3 {
		t.Fatalf("dedup count=%d err=%v", count, err)
	}
	replace := map[string]any{"memory_id": old.ID, "version": 1, "content": "navy theme"}
	applyMemory(t, manager, a, memory.Supersede, replace)
	applyMemory(t, manager, a, memory.Supersede, replace)
	prior, err := db.Memory(t.Context(), a, old.ID)
	if err != nil || prior.Status != "SUPERSEDED" || prior.SupersededBy == nil || *prior.SupersededBy != newRef.ID || prior.Version != 2 {
		t.Fatalf("invalid superseded row %+v err=%v", prior, err)
	}
	for _, scope := range []store.MemoryScope{a, b, c} {
		want := old
		if scope == a {
			want = newRef
		}
		active, err := manager.Recheck(t.Context(), scope, []store.MemoryRef{old, newRef, {ID: want.ID, Version: 99}})
		if err != nil || len(active) != 1 || active[want] == "" {
			t.Fatalf("scope %+v active %v err=%v", scope, active, err)
		}
	}
	if err := memoryChange(t, manager, b, memory.Delete, map[string]any{"memory_id": newRef.ID, "version": 1}); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("cross-tenant delete succeeded: %v", err)
	}
	applyMemory(t, manager, a, memory.Invalidate, map[string]any{"memory_id": newRef.ID, "version": 1})
	if err := memoryChange(t, manager, a, memory.Remember, map[string]any{"content": "navy theme"}); !errors.Is(err, memory.ErrTombstone) {
		t.Fatalf("invalidated memory revived: %v", err)
	}
	applyMemory(t, manager, a, memory.Delete, map[string]any{"memory_id": newRef.ID, "version": 2})
	deleted, err := db.Memory(t.Context(), a, newRef.ID)
	if err != nil || deleted.Status != "DELETED" || deleted.Version != 3 || deleted.Content != "" {
		t.Fatalf("invalid tombstone %+v err=%v", deleted, err)
	}
	if err := db.CreateMemory(t.Context(), store.MemoryItem{MemoryScope: a, ID: "legacy", Content: " legacy preference "}); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteMemory(t.Context(), a, "legacy", 1); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"amber theme", "navy theme", "legacy preference"} {
		if err := memoryChange(t, manager, a, memory.Remember, map[string]any{"content": content}); !errors.Is(err, memory.ErrTombstone) {
			t.Fatalf("%s resurrected: %v", content, err)
		}
	}
}

func TestH3MySQLRevocationRecheckedOnEightModelRequests(t *testing.T) {
	service, db := mysqlHarness(t)
	manager := memory.Manager{DB: db.DB}
	scope := store.MemoryScope{UserID: 1, WorkspaceID: 1}
	const content = "retired-amber-pref"
	ref := store.MemoryRef{ID: store.MemoryContentID(content), Version: 1}
	applyMemory(t, manager, scope, memory.Remember, map[string]any{"content": content})
	seedCompaction(t, db, &ref)
	builder := hcontext.Builder{Store: db, Memory: manager, Model: h2Model(func(_ context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
		return summaryStream(req, "")
	}), Window: 1800, OutputReserve: 256}
	req, _, err := builder.Build(t.Context(), "session", scope, nil)
	if err != nil || strings.Count(req.Messages[0].Content, content) < 2 {
		t.Fatalf("test memory was not injected via both paths: %v", err)
	}
	cp, err := db.LatestCheckpoint(t.Context(), "session")
	if err != nil || !strings.Contains(cp.Summary, content) {
		t.Fatalf("checkpoint missing test memory: %+v %v", cp, err)
	}
	// A contaminated assistant reply survived in the recent uncompressed tail.
	appendContextMessage(t, db, "derived-tail", provider.Message{Role: "assistant", Content: "repeat " + content, MemoryRefs: []store.MemoryRef{ref}})
	applyMemory(t, manager, scope, memory.Invalidate, map[string]any{"memory_id": ref.ID, "version": 1})

	requests := make(chan provider.Request, 9)
	var attempt atomic.Int32
	runtime := New(service, db, h2Model(func(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
		if attempt.Add(1) == 1 {
			requests <- req
			return nil, errors.New("force retry")
		}
		requests <- req
		return h2Events(provider.StreamEvent{Kind: provider.TextDelta, Text: "fresh reply"}, provider.StreamEvent{Kind: provider.Done}), nil
	}), nil)
	service.InProcess = runtime
	startExecutor(t, runtime)
	for i := range 7 {
		run, err := service.Start(t.Context(), "session", 1, agent.StartInput{Instruction: fmt.Sprintf("request %d after revocation", i)})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			requireStatus(t, service, run.ID, agent.Incomplete)
			if _, err := service.Control(t.Context(), "session", run.ID, 1, "continue", ""); err != nil {
				t.Fatal(err)
			}
		}
		requireStatus(t, service, run.ID, agent.Succeeded)
	}
	for i := range 8 {
		req := nextRequest(t, requests)
		for _, msg := range req.Messages {
			if strings.Contains(msg.Content, content) || strings.Contains(msg.Content, "Earlier conversation") {
				t.Fatalf("request %d revived stale context: %s", i, msg.Content)
			}
		}
	}
	if attempt.Load() != 8 {
		t.Fatalf("expected eight requests, got %d", attempt.Load())
	}
	still, err := db.LatestCheckpoint(t.Context(), "session")
	if err != nil || still.CompactUptoSeq != cp.CompactUptoSeq || still.Summary != cp.Summary {
		t.Fatal("expected existing checkpoint to be suppressed at request time")
	}
	t.Log("8/8 model requests omitted the revoked memory, derived assistant reply and stale checkpoint, including Continue")
}

func TestH3MySQLMemoryToolRequiresApproval(t *testing.T) {
	service, db := mysqlHarness(t)
	manager := memory.Manager{DB: db.DB}
	scope := store.MemoryScope{UserID: 1, WorkspaceID: 1}
	var call provider.Call
	call.ID, call.Type = "provider-memory", "function"
	call.Function.Name, call.Function.Arguments = memory.Remember, `{"content":"approved durable memory"}`
	ref := store.MemoryRef{ID: store.MemoryContentID("approved durable memory"), Version: 1}
	model := h2Model(func(_ context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
		if len(req.Tools) != 1 || req.Tools[0].Name != memory.Remember {
			return nil, errors.New("memory tool not in allowed scope")
		}
		if req.Messages[len(req.Messages)-1].Role == "user" {
			return h2Events(provider.StreamEvent{Kind: provider.ToolCall, Call: call}, provider.StreamEvent{Kind: provider.Done}), nil
		}
		return h2Events(provider.StreamEvent{Kind: provider.TextDelta, Text: "handled"}, provider.StreamEvent{Kind: provider.Done}), nil
	})
	runtime := New(service, db, model, nil)
	service.InProcess = runtime
	startExecutor(t, runtime)
	for _, decision := range []string{"deny", "allow"} {
		run, err := service.Start(t.Context(), "session", 1, agent.StartInput{Instruction: "Remember my preference", AllowedTools: `["remember"]`})
		if err != nil {
			t.Fatal(err)
		}
		permission := pendingApproval(t, service, run.ID)
		active, err := manager.Recheck(t.Context(), scope, []store.MemoryRef{ref})
		if err != nil || len(active) != 0 {
			t.Fatalf("memory changed before approval: %v, %v", active, err)
		}
		if err := service.ResolvePermission(t.Context(), run.ID, permission, 1, agent.PermissionDecision{ResponseID: decision, Decision: decision}); err != nil {
			t.Fatal(err)
		}
		requireStatus(t, service, run.ID, agent.Succeeded)
		active, err = manager.Recheck(t.Context(), scope, []store.MemoryRef{ref})
		if err != nil || (active[ref] != "") != (decision == "allow") {
			t.Fatalf("decision %s left unexpected memory state: %v, %v", decision, active, err)
		}
	}
}

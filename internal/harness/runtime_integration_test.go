package harness

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
)

type h2Model func(context.Context, provider.Request) (<-chan provider.StreamEvent, error)

func (f h2Model) Stream(ctx context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
	return f(ctx, req)
}

func h2Events(events ...provider.StreamEvent) <-chan provider.StreamEvent {
	ch := make(chan provider.StreamEvent, len(events))
	for _, event := range events {
		ch <- event
	}
	close(ch)
	return ch
}

func mysqlHarness(t *testing.T) (*agent.Service, store.MySQL) {
	t.Helper()
	dsn := os.Getenv("H2_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set H2_MYSQL_DSN to run against an isolated MySQL schema")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid H2_MYSQL_DSN")
	}
	cfg.DBName = ""
	cfg.Timeout = 4 * time.Second
	cfg.ParseTime = true
	cfg.Collation = "utf8mb4_unicode_ci"
	if cfg.Params == nil {
		cfg.Params = make(map[string]string)
	}
	cfg.Params["charset"] = "utf8mb4"
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	name := "harness_h2_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
			t.Error(err)
		}
	})
	cfg.DBName = name
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(20)
	schema, err := os.ReadFile("../../docs/devops/mysql/sql/001-init-hex-workspace.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"workspace_conversation", "agent_run", "agent_run_command", "agent_run_lifecycle_event", "agent_run_permission_request", "harness_session_event", "harness_compaction_checkpoint", "harness_memory_item"} {
		pattern := regexp.MustCompile("(?ms)^CREATE TABLE IF NOT EXISTS `?" + table + "`? \\(.*?^\\) ENGINE=[^;]+;")
		stmt := pattern.Find(schema)
		if len(stmt) == 0 {
			t.Fatalf("missing schema for %s", table)
		}
		if _, err := db.ExecContext(t.Context(), string(stmt)); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO workspace_conversation
  (conversation_id,workspace_id,user_id,runtime_mode) VALUES ('session',1,1,'inprocess')`); err != nil {
		t.Fatal(err)
	}
	return &agent.Service{Store: agent.Store{DB: db}}, store.MySQL{DB: db}
}

func startExecutor(t *testing.T, r *Runtime) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("executor did not release its run")
		}
	}
	t.Cleanup(stop)
	return stop
}

func requireStatus(t *testing.T, s *agent.Service, id string, want agent.Status) agent.Run {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		got, err := s.Store.Run(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == want {
			return got
		}
		select {
		case <-ctx.Done():
			t.Fatalf("status=%v want %v", got.Status, want)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func nextRequest(t *testing.T, requests <-chan provider.Request) provider.Request {
	t.Helper()
	select {
	case req := <-requests:
		return req
	case <-time.After(5 * time.Second):
		t.Fatal("model did not receive next request")
		return provider.Request{}
	}
}

func TestMySQLRunControlLifecycle(t *testing.T) {
	service, events := mysqlHarness(t)
	requests := make(chan provider.Request, 8)
	var attempts atomic.Int32
	newModel := h2Model(func(_ context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
		requests <- req
		if attempts.Add(1) == 3 {
			return nil, errors.New("injected provider failure")
		}
		return make(chan provider.StreamEvent), nil
	})
	api := New(service, events, newModel, nil)
	service.InProcess = api
	startExecutor(t, New(service, events, newModel, nil))
	startExecutor(t, New(service, events, newModel, nil))
	run, err := service.Start(t.Context(), "session", 1, agent.StartInput{Instruction: "original"})
	if err != nil {
		t.Fatal(err)
	}
	nextRequest(t, requests)
	command := func(kind, input string) {
		t.Helper()
		if _, err := service.Control(t.Context(), "session", run.ID, 1, kind, input); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	command("pause", "")
	requireStatus(t, service, run.ID, agent.Paused)
	command("resume", "")
	nextRequest(t, requests)
	command("steer", "change direction")
	req := nextRequest(t, requests)
	if len(req.Messages) != 3 || req.Messages[0].Role != "system" || req.Messages[1].Content != "original" || req.Messages[2].Content != "change direction" {
		t.Fatalf("wrong steering context: %+v", req.Messages)
	}
	requireStatus(t, service, run.ID, agent.Incomplete)
	command("continue", "")
	replay := nextRequest(t, requests)
	if !slices.EqualFunc(replay.Messages, req.Messages, func(a, b provider.Message) bool { return a.Content == b.Content && a.Role == b.Role }) {
		t.Fatalf("continue changed original session context: %+v", replay.Messages)
	}
	command("cancel", "")
	requireStatus(t, service, run.ID, agent.Cancelled)
	lifecycle, err := api.Lifecycle(t.Context(), run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for i, event := range lifecycle {
		if event.Sequence != int64(i+1) {
			t.Fatalf("sequence gap: %+v", lifecycle)
		}
		kinds = append(kinds, event.Type)
	}
	want := []string{"AgentRunStarted", "AgentRunPaused", "AgentRunResumed", "AgentRunIncomplete", "AgentRunContinued", "AgentRunCancelled"}
	if !slices.Equal(kinds, want) {
		t.Fatalf("lifecycle=%v want %v", kinds, want)
	}
}

type stopBeforeDispatch struct {
	store.MySQL
	reached chan struct{}
}

func (s stopBeforeDispatch) Append(ctx context.Context, event store.Event) (store.Event, bool, error) {
	if event.Type == "tool_started" {
		close(s.reached)
		<-ctx.Done()
		return store.Event{}, false, ctx.Err()
	}
	return s.MySQL.Append(ctx, event)
}

func pendingApproval(t *testing.T, service *agent.Service, run string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		var request string
		err := service.Store.DB.QueryRowContext(ctx, `SELECT request_id FROM agent_run_permission_request WHERE run_id=? AND status=0`, run).Scan(&request)
		if err == nil {
			return request
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("permission was never persisted")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func TestMySQLRestartAfterApprovalReceipt(t *testing.T) {
	service, events := mysqlHarness(t)
	var invoked atomic.Int32
	requests := make(chan provider.Request, 8)
	var pc provider.Call
	pc.ID, pc.Type = "provider-read", "function"
	pc.Function.Name, pc.Function.Arguments = "get_document", `{"documentId":1,"versionId":2}`
	model := h2Model(func(_ context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
		requests <- req
		if len(req.Messages) == 2 {
			return h2Events(provider.StreamEvent{Kind: provider.ToolCall, Call: pc}, provider.StreamEvent{Kind: provider.Done}), nil
		}
		return h2Events(provider.StreamEvent{Kind: provider.TextDelta, Text: "recovered"}, provider.StreamEvent{Kind: provider.Done}), nil
	})
	tools := map[string]agent.Tool{"get_document": func(_ context.Context, _ agent.Run, _ agent.CapabilityRequest) (any, error) {
		invoked.Add(1)
		return "same invocation", nil
	}}
	api := New(service, events, model, tools)
	service.InProcess = api
	fault := stopBeforeDispatch{MySQL: events, reached: make(chan struct{})}
	stop := startExecutor(t, New(service, fault, model, tools))
	run, err := service.Start(t.Context(), "session", 1, agent.StartInput{Instruction: "read", AllowedTools: `["get_document"]`})
	if err != nil {
		t.Fatal(err)
	}
	nextRequest(t, requests)
	permission := pendingApproval(t, service, run.ID)
	if err := service.ResolvePermission(t.Context(), run.ID, permission, 1, agent.PermissionDecision{ResponseID: "approved", Decision: "allow"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fault.reached:
	case <-time.After(5 * time.Second):
		t.Fatal("executor did not reach injected crash window")
	}
	stop()
	requireStatus(t, service, run.ID, agent.Running)
	startExecutor(t, New(service, events, model, tools))
	recovered := nextRequest(t, requests)
	requireStatus(t, service, run.ID, agent.Succeeded)
	if len(recovered.Messages) != 4 || recovered.Messages[3].ToolCallID != pc.ID || invoked.Load() != 1 {
		t.Fatalf("recovery forwarded %+v, invocations=%d", recovered.Messages, invoked.Load())
	}
	var result agent.CapabilityResult
	if err := json.Unmarshal([]byte(recovered.Messages[3].Content), &result); err != nil || result.Data != "same invocation" ||
		permission != "permission_"+result.CallID {
		t.Fatalf("recovered wrong stable ID or output: %+v err=%v", result, err)
	}
	var count int
	if err := service.Store.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM agent_run_permission_request WHERE run_id=?`, run.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("permission receipt count=%d err=%v", count, err)
	}
}

func TestMySQLSteerInterruptsToolApproval(t *testing.T) {
	service, events := mysqlHarness(t)
	requests := make(chan provider.Request, 8)
	var invoked atomic.Int32
	var call provider.Call
	call.ID = "tool-from-interrupted-turn"
	call.Function.Name, call.Function.Arguments = "list_folder", `{}`
	model := h2Model(func(_ context.Context, req provider.Request) (<-chan provider.StreamEvent, error) {
		requests <- req
		if len(req.Messages) == 2 {
			return h2Events(provider.StreamEvent{Kind: provider.ToolCall, Call: call}, provider.StreamEvent{Kind: provider.Done}), nil
		}
		return h2Events(provider.StreamEvent{Kind: provider.TextDelta, Text: "new direction"}, provider.StreamEvent{Kind: provider.Done}), nil
	})
	tools := map[string]agent.Tool{"list_folder": func(context.Context, agent.Run, agent.CapabilityRequest) (any, error) {
		invoked.Add(1)
		return nil, nil
	}}
	api := New(service, events, model, tools)
	service.InProcess = api
	startExecutor(t, New(service, events, model, tools))
	run, err := service.Start(t.Context(), "session", 1, agent.StartInput{Instruction: "read", AllowedTools: `["list_folder"]`})
	if err != nil {
		t.Fatal(err)
	}
	nextRequest(t, requests)
	permission := pendingApproval(t, service, run.ID)
	if _, err := service.Control(t.Context(), "session", run.ID, 1, "steer", "skip this read"); err != nil {
		t.Fatal(err)
	}
	req := nextRequest(t, requests)
	requireStatus(t, service, run.ID, agent.Succeeded)
	if len(req.Messages) != 5 || req.Messages[3].ToolCallID != call.ID || !strings.Contains(req.Messages[3].Content, "not_started") ||
		req.Messages[4].Content != "skip this read" || invoked.Load() != 0 {
		t.Fatalf("interrupted context=%+v invocations=%d", req.Messages, invoked.Load())
	}
	status, _, err := api.permissionReceipt(t.Context(), run.ID, permission)
	if err != nil || status != 3 {
		t.Fatalf("abandoned permission status=%d err=%v", status, err)
	}
	closed, err := events.Event(t.Context(), run.ConversationID, run.ID+":permission_closed:"+permission)
	if err != nil || closed.Type != "permission_closed" {
		t.Fatalf("missing permission closure: %+v err=%v", closed, err)
	}
}

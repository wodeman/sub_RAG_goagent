package harness

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	hcontext "github.com/wodeman/sub_RAG_goagent/internal/harness/context"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/loop"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/memory"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/recovery"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/tool"
)

const pollInterval = 250 * time.Millisecond

type Runtime struct {
	service     *agent.Service
	events      store.Store
	provider    provider.LLMProvider
	tools       map[string]agent.Tool
	mutex       sync.Mutex
	permissions map[string]chan struct{}
	wake        chan struct{}
	Pipeline    tool.Pipeline
	Context     hcontext.Builder
}

func New(service *agent.Service, events store.Store, model provider.LLMProvider, tools map[string]agent.Tool) *Runtime {
	memories := memory.Manager{DB: service.Store.DB}
	tools = maps.Clone(tools)
	if tools == nil {
		tools = make(map[string]agent.Tool)
	}
	memories.Register(tools)
	return &Runtime{service: service, events: events, provider: model, tools: tools,
		Context:     hcontext.Builder{Store: events, Memory: memories, Model: model},
		permissions: make(map[string]chan struct{}), wake: make(chan struct{}, 1)}
}

var _ agent.RuntimeClient = (*Runtime)(nil)

func commandEvent(cmd agent.Command) (string, string) {
	if cmd.Type == "CancelRun" {
		return "cancel:" + cmd.RunID, "cancel_command"
	}
	return "command:" + cmd.ID, strings.ToLower(strings.TrimSuffix(cmd.Type, "Run")) + "_command"
}

func (r *Runtime) Send(ctx context.Context, cmd agent.Command) (agent.Decision, error) {
	decision := agent.Decision{ID: cmd.ID, RunID: cmd.RunID, Status: "ACCEPTED"}
	reject := func(reason string) (agent.Decision, error) {
		decision.Status, decision.Reason = "REJECTED", &reason
		return decision, nil
	}
	key, kind := commandEvent(cmd)
	if saved, err := r.events.Event(ctx, cmd.ConversationID, key); err == nil {
		if saved.RunID != cmd.RunID || saved.Type != kind {
			return reject("COMMAND_CONFLICT")
		}
		return decision, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return agent.Decision{}, err
	}
	run, err := r.run(ctx, cmd.RunID)
	if err != nil {
		return agent.Decision{}, err
	}
	if run.ConversationID != cmd.ConversationID {
		return reject("SESSION_MISMATCH")
	}
	var input struct{ Instruction string }
	if len(cmd.Payload) > 0 && json.Unmarshal(cmd.Payload, &input) != nil {
		return reject("INVALID_PAYLOAD")
	}
	switch cmd.Type {
	case "StartRun":
		if run.Status != agent.Pending || cmd.ID != "start_"+run.ID {
			return reject("RUN_NOT_PENDING")
		}
	case "CancelRun":
		if run.Status.Terminal() {
			return reject("RUN_TERMINAL")
		}
	case "PauseRun", "SteerRun":
		if run.Status != agent.Running {
			return reject("RUN_NOT_RUNNING")
		}
		if cmd.Type == "SteerRun" && strings.TrimSpace(input.Instruction) == "" {
			return reject("EMPTY_STEERING")
		}
	case "ResumeRun":
		if run.Status != agent.Paused {
			return reject("RUN_NOT_PAUSED")
		}
	case "ContinueRun":
		if run.Status != agent.Incomplete {
			return reject("RUN_NOT_INCOMPLETE")
		}
		if err := r.validateContinuation(ctx, run); err != nil {
			if errors.Is(err, errRecoveryContract) {
				return reject("RUN_NOT_RECOVERABLE")
			}
			return agent.Decision{}, err
		}
	default:
		return reject("UNSUPPORTED_COMMAND")
	}
	raw, err := json.Marshal(cmd)
	if err != nil {
		return agent.Decision{}, err
	}
	// Appending and checking the run share the conversation-to-run lock
	// order used by lifecycle projection.
	tx, err := r.service.Store.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return agent.Decision{}, err
	}
	defer tx.Rollback()
	saved, inserted, err := r.events.AppendTx(ctx, tx, store.Event{SessionID: cmd.ConversationID,
		RunID: cmd.RunID, Key: key, Type: kind, Payload: raw})
	if err != nil {
		return agent.Decision{}, err
	}
	if saved.RunID != cmd.RunID || saved.Type != kind {
		return reject("COMMAND_CONFLICT")
	}
	if inserted {
		var status agent.Status
		var sequence int64
		if err := tx.QueryRowContext(ctx, "SELECT status,lifecycle_sequence FROM agent_run WHERE run_id=? FOR UPDATE", run.ID).
			Scan(&status, &sequence); err != nil {
			return agent.Decision{}, err
		}
		if (cmd.Type != "CancelRun" && status != run.Status) || status.Terminal() ||
			(cmd.Type == "ContinueRun" && sequence != run.Sequence) {
			return reject("RUN_STATE_CHANGED")
		}
	}
	if err := tx.Commit(); err != nil {
		return agent.Decision{}, err
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return decision, nil
}

var (
	errRecoveryContract = errors.New("invalid run recovery contract")
	errPendingControl   = errors.New("run has a pending control command")
)

func (r *Runtime) validateContinuation(ctx context.Context, run agent.Run) error {
	start, err := r.events.Event(ctx, run.ConversationID, "command:start_"+run.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return errRecoveryContract
	}
	if err != nil {
		return err
	}
	if start.RunID != run.ID || start.Type != "start_command" {
		return errRecoveryContract
	}
	events, err := r.Lifecycle(ctx, run.ID, run.Sequence-1)
	if err != nil {
		return err
	}
	if len(events) != 1 || events[0].Sequence != run.Sequence || events[0].Type != "AgentRunIncomplete" {
		return errRecoveryContract
	}
	_, err = r.recover(ctx, run)
	return err
}

func (r *Runtime) State(ctx context.Context, id string) (agent.RuntimeState, error) {
	run, err := r.run(ctx, id)
	return agent.RuntimeState{RunID: run.ID, ConversationID: run.ConversationID}, err
}

func (r *Runtime) run(ctx context.Context, id string) (agent.Run, error) {
	run, err := r.service.Store.Run(ctx, id)
	if errors.Is(err, agent.ErrNotFound) {
		err = agent.ErrRuntimeNotFound
	}
	return run, err
}

func (r *Runtime) CommandState(ctx context.Context, id string) (agent.CommandState, error) {
	var state agent.CommandState
	var session, kind string
	err := r.service.Store.DB.QueryRowContext(ctx, `SELECT c.command_id,c.run_id,c.decision,c.command_type,r.conversation_id
      FROM agent_run_command c JOIN agent_run r ON r.run_id=c.run_id WHERE c.command_id=?`, id).
		Scan(&state.ID, &state.RunID, &state.Decision, &kind, &session)
	if errors.Is(err, sql.ErrNoRows) {
		return state, agent.ErrRuntimeNotFound
	}
	if err != nil {
		return state, err
	}
	key := "command:" + id
	if kind == "CancelRun" {
		key = "cancel:" + state.RunID
	}
	_, err = r.events.Event(ctx, session, key)
	if err == nil {
		state.Decision = "ACCEPTED"
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return state, err
	}
	if state.Decision == "UNKNOWN" {
		return state, agent.ErrRuntimeNotFound
	}
	return state, nil
}

func (r *Runtime) Reconcile(ctx context.Context, id string) (agent.CommandState, error) {
	result, err := r.CommandState(ctx, id)
	if errors.Is(err, agent.ErrRuntimeNotFound) {
		return agent.CommandState{ID: id, Status: "NOT_FOUND"}, nil
	}
	return result, err
}

// Run is the executor role. Both all and split deployments consume the same
// durable inbox. A connection-owned lock permits takeover after a crash.
func (r *Runtime) Run(ctx context.Context) {
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	slots := make(chan struct{}, 8)
	var active sync.WaitGroup
	defer active.Wait()
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		if available := cap(slots) - len(slots); available > 0 {
			queued, err := r.queued(ctx, available)
			if err != nil && ctx.Err() == nil {
				slog.Error("harness could not read its inbox")
			}
			for _, run := range queued {
				slots <- struct{}{}
				active.Go(func() {
					defer func() { <-slots }()
					r.execute(ctx, run)
				})
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-r.wake:
		}
	}
}

func (r *Runtime) queued(ctx context.Context, limit int) ([]agent.Run, error) {
	rows, err := r.service.Store.DB.QueryContext(ctx, `SELECT r.run_id,r.conversation_id
 FROM agent_run r JOIN workspace_conversation c ON c.conversation_id=r.conversation_id
 JOIN harness_session_event q ON q.session_id=r.conversation_id AND q.event_key=CONCAT('command:start_',r.run_id)
 WHERE c.runtime_mode='inprocess'
 AND IS_FREE_LOCK(SHA2(CONCAT('harness:',DATABASE(),':',r.run_id),256))=1
 AND (r.status IN (0,1) OR (r.status IN (2,3) AND EXISTS (
  SELECT 1 FROM harness_session_event e
  WHERE e.session_id=r.conversation_id AND e.run_id=r.run_id
  AND (e.event_type='cancel_command' OR
    ((r.status=2 AND e.event_type='resume_command') OR (r.status=3 AND e.event_type='continue_command'))
    AND NOT EXISTS (SELECT 1 FROM harness_session_event applied WHERE applied.session_id=e.session_id
      AND applied.event_key=CONCAT(e.run_id,':applied:',SUBSTRING(e.event_key,9))))
 )))
 ORDER BY r.id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []agent.Run
	for rows.Next() {
		var run agent.Run
		if err := rows.Scan(&run.ID, &run.ConversationID); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

func (r *Runtime) claim(ctx context.Context, runID string) (func(), bool, error) {
	conn, err := r.service.Store.DB.Conn(ctx)
	if err != nil {
		return nil, false, err
	}
	release := func() {
		defer conn.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var released sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(SHA2(CONCAT('harness:',DATABASE(),':',?),256))", runID).Scan(&released); err != nil || released.Int64 != 1 {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}
	var locked sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(SHA2(CONCAT('harness:',DATABASE(),':',?),256),0)", runID).Scan(&locked); err != nil || !locked.Valid {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		conn.Close()
		if err == nil {
			err = errors.New("MySQL could not acquire the harness run lock")
		}
		return nil, false, err
	}
	if locked.Int64 != 1 {
		conn.Close()
		return nil, false, nil
	}
	return release, true, nil
}

func (r *Runtime) execute(ctx context.Context, queued agent.Run) {
	release, claimed, err := r.claim(ctx, queued.ID)
	if err != nil || !claimed {
		return
	}
	defer release()
	run, err := r.run(ctx, queued.ID)
	if err != nil || run.Status.Terminal() {
		return
	}
	ctx, cancel := context.WithCancelCause(ctx)
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		r.watchCancellation(ctx, cancel, run)
	}()
	defer func() { cancel(nil); <-watcherDone }()
	defer func() {
		if recover() != nil {
			finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			_ = r.project(finish, run, "AgentRunFailed", "HARNESS_PANIC", "")
		}
	}()
	control := r.newControls(run, cancel)
	if err := control.refresh(ctx); err != nil {
		return
	}
	if control.cancelled {
		_ = r.project(context.WithoutCancel(ctx), run, "AgentRunCancelled", "", "")
		return
	}
	if run.Status == agent.Incomplete {
		if err := control.continueRun(ctx); err != nil {
			slog.Error("harness could not continue its run", "runId", run.ID, "error", err)
			return
		}
		if control.status != agent.Running {
			return
		}
	}
	scope := store.MemoryScope{UserID: run.UserID, WorkspaceID: run.WorkspaceID}
	hooks := loop.Hooks{
		BuildRequest: func(ctx context.Context, tools []provider.Tool) (provider.Request, []store.MemoryRef, error) {
			return r.Context.Build(ctx, run.ConversationID, scope, tools)
		},
		Lifecycle: func(ctx context.Context, kind, code string) error {
			return r.project(ctx, run, kind, code, "")
		},
		Record: func(ctx context.Context, key, kind string, payload any) error {
			_, _, err := r.append(ctx, run, key, kind, payload)
			return err
		},
		Approve: func(ctx context.Context, p agent.PermissionRequest) (bool, error) {
			return r.approve(ctx, run, p)
		},
		Invoke: func(ctx context.Context, call agent.CapabilityRequest) agent.CapabilityResult {
			return r.service.Store.Invoke(ctx, call, r.tools)
		},
		Recovery: func(ctx context.Context) (recovery.State, error) { return r.recover(ctx, run) },
		PermissionExists: func(ctx context.Context, id string) (bool, error) {
			_, _, err := r.permissionReceipt(ctx, run.ID, id)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return err == nil, err
		},
		AbandonPermission: func(ctx context.Context, id string) error {
			return r.abandonPermission(ctx, run, id)
		},
		MutationReceipt: r.Pipeline.MutationReceipt,
		Gate:            control.gate,
		Phase:           control.phase,
	}
	worker := loop.Loop{Provider: r.provider, Tools: append(slices.Clone(workspaceTools), memory.Tools()...), Hooks: hooks, Pipeline: r.Pipeline}
	if err := worker.Run(ctx, run, nil); err != nil && !errors.Is(err, errPendingControl) {
		slog.Error("harness lifecycle could not be projected", "runId", run.ID, "error", err)
	}
}

func (r *Runtime) watchCancellation(ctx context.Context, cancel context.CancelCauseFunc, run agent.Run) {
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for {
		if _, err := r.events.Event(ctx, run.ConversationID, "cancel:"+run.ID); err == nil {
			cancel(loop.ErrCancelled)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (r *Runtime) append(ctx context.Context, run agent.Run, key, kind string, payload any) (store.Event, bool, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return store.Event{}, false, err
	}
	return r.events.Append(ctx, store.Event{SessionID: run.ConversationID, RunID: run.ID, Key: run.ID + ":" + key, Type: kind, Payload: raw})
}

func (r *Runtime) project(ctx context.Context, run agent.Run, kind, code, command string) error {
	current, err := r.run(ctx, run.ID)
	if err != nil || current.Status.Terminal() {
		return err
	}
	sequence := current.Sequence + 1
	key := fmt.Sprintf("%s:lifecycle:%d", run.ID, sequence)
	event := agent.LifecycleEvent{ID: key, RunID: run.ID, ConversationID: run.ConversationID,
		Type: kind, Sequence: sequence, OccurredAt: time.Now().UTC()}
	if code != "" {
		message := "The in-process agent could not complete the run"
		event.Payload.FailureCode, event.Payload.FailureMessage = &code, &message
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return r.service.ProjectWith(ctx, event, func(tx *sql.Tx) error {
		_, _, err := r.events.AppendTx(ctx, tx, store.Event{SessionID: run.ConversationID, RunID: run.ID,
			Key: key, Type: "lifecycle", Payload: raw})
		if err == nil && kind != "AgentRunCancelled" && (kind == "AgentRunSucceeded" || kind == "AgentRunFailed" || kind == "AgentRunIncomplete") {
			var pending bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS (
    SELECT 1 FROM harness_session_event e WHERE e.session_id=? AND e.run_id=?
    AND (e.event_type='cancel_command' OR (? AND e.event_type IN ('pause_command','steer_command')
      AND NOT EXISTS (SELECT 1 FROM harness_session_event a WHERE a.session_id=e.session_id AND a.event_key=CONCAT(
       e.run_id,IF(e.event_type='steer_command',':steer:',':applied:'),SUBSTRING(e.event_key,9)))))
   )`, run.ConversationID, run.ID, kind == "AgentRunSucceeded").Scan(&pending)
			if err == nil && pending {
				return errPendingControl
			}
		}
		if err == nil && (kind == "AgentRunCancelled" || kind == "AgentRunFailed" || kind == "AgentRunSucceeded") {
			_, err = tx.ExecContext(ctx, `UPDATE agent_run_permission_request SET status=3,resolved_at=NOW() WHERE run_id=? AND status=0`, run.ID)
		}
		if err != nil || command == "" {
			return err
		}
		_, _, err = r.events.AppendTx(ctx, tx, store.Event{SessionID: run.ConversationID, RunID: run.ID,
			Key: run.ID + ":applied:" + command, Type: "control_applied", Payload: json.RawMessage("null")})
		return err
	})
}

func (r *Runtime) Lifecycle(ctx context.Context, id string, after int64) ([]agent.LifecycleEvent, error) {
	run, err := r.run(ctx, id)
	if err != nil {
		return nil, err
	}
	var events []agent.LifecycleEvent
	err = r.replay(ctx, run.ConversationID, run.ID, func(saved store.Event) error {
		if saved.Type != "lifecycle" {
			return nil
		}
		var event agent.LifecycleEvent
		if err := recovery.Decode(saved, &event); err != nil {
			return err
		}
		if event.Sequence > after {
			events = append(events, event)
		}
		return nil
	})
	return events, err
}

func (r *Runtime) recover(ctx context.Context, run agent.Run) (recovery.State, error) {
	var events []store.Event
	if err := r.replay(ctx, run.ConversationID, run.ID, func(saved store.Event) error {
		switch saved.Type {
		case "text_delta", "usage":
			saved.Payload = nil
			events = append(events, saved)
		case "message", "steer_message", "model_attempt", "tool_started", "tool_result", "tool_intent":
			events = append(events, saved)
		}
		return nil
	}); err != nil {
		return recovery.State{}, err
	}
	return recovery.Rebuild(events)
}

func (r *Runtime) transcript(ctx context.Context, run agent.Run) ([]agent.Message, error) {
	return r.readTranscript(ctx, run, "")
}

func (r *Runtime) readTranscript(ctx context.Context, run agent.Run, excludeRun string) ([]agent.Message, error) {
	result := []agent.Message{}
	err := r.replay(ctx, run.ConversationID, "", func(event store.Event) error {
		if (event.Type != "message" && event.Type != "steer_message") || event.RunID == excludeRun {
			return nil
		}
		var message provider.Message
		if err := json.Unmarshal(event.Payload, &message); err != nil {
			return err
		}
		if message.Role == "tool" || message.Content == "" {
			return nil
		}
		result = append(result, agent.Message{ID: fmt.Sprintf("transcript-%d", event.Seq), Sequence: event.Seq,
			Role: message.Role, Content: message.Content, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano)})
		return nil
	})
	return result, err
}

func (r *Runtime) Messages(ctx context.Context, id string) ([]agent.Message, error) {
	run, err := r.run(ctx, id)
	if err != nil {
		return nil, err
	}
	return r.transcript(ctx, run)
}

func (r *Runtime) replay(ctx context.Context, session, run string, visit func(store.Event) error) error {
	var after int64
	for {
		events, err := r.events.Events(ctx, session, run, after, 256)
		if err != nil {
			return err
		}
		for _, event := range events {
			if err := visit(event); err != nil {
				return err
			}
			after = event.Seq
		}
		if len(events) < 256 {
			return nil
		}
	}
}

func (r *Runtime) approve(ctx context.Context, run agent.Run, p agent.PermissionRequest) (bool, error) {
	status, _, err := r.permissionReceipt(ctx, run.ID, p.ID)
	if err == nil && status != 0 {
		return status == 1, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	signal := make(chan struct{}, 1)
	r.mutex.Lock()
	r.permissions[p.ID] = signal
	r.mutex.Unlock()
	defer func() {
		r.mutex.Lock()
		delete(r.permissions, p.ID)
		r.mutex.Unlock()
	}()
	if errors.Is(err, sql.ErrNoRows) {
		if err := r.service.ReceivePermission(ctx, p); err != nil {
			return false, err
		}
	}
	if _, _, err := r.append(ctx, run, p.ID, "permission_requested", p); err != nil {
		return false, err
	}
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for {
		status, _, err := r.permissionReceipt(ctx, run.ID, p.ID)
		if err != nil || status != 0 {
			return status == 1, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-signal:
		case <-tick.C:
		}
	}
}

func (r *Runtime) abandonPermission(ctx context.Context, run agent.Run, id string) error {
	status, _, err := r.permissionReceipt(ctx, run.ID, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && status != 0) {
		return nil
	}
	if err != nil {
		return err
	}
	tx, err := r.service.Store.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	raw, err := json.Marshal(map[string]string{"requestId": id})
	if err != nil {
		return err
	}
	if _, _, err := r.events.AppendTx(ctx, tx, store.Event{SessionID: run.ConversationID, RunID: run.ID,
		Key: run.ID + ":permission_closed:" + id, Type: "permission_closed", Payload: raw}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE agent_run_permission_request SET status=3,resolved_at=NOW()
  WHERE run_id=? AND request_id=? AND status=0`, run.ID, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Runtime) permissionReceipt(ctx context.Context, run, id string) (int, sql.NullString, error) {
	var status int
	var response sql.NullString
	err := r.service.Store.DB.QueryRowContext(ctx, `SELECT status,response_id FROM agent_run_permission_request
      WHERE request_id=? AND run_id=?`, id, run).Scan(&status, &response)
	return status, response, err
}

func (r *Runtime) Permission(ctx context.Context, run, id string, decision agent.PermissionDecision) (bool, error) {
	status, response, err := r.permissionReceipt(ctx, run, id)
	if err != nil {
		return false, err
	}
	if response.String != decision.ResponseID || !response.Valid ||
		!((status == 1 && decision.Decision == "allow") || (status == 2 && decision.Decision == "deny")) {
		return false, nil
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()
	select {
	case r.permissions[id] <- struct{}{}:
	default:
	}
	return true, nil
}

func workspaceTool(name, description, properties, required string) provider.Tool {
	var schema strings.Builder
	fmt.Fprintf(&schema, `{"type":"object","properties":{%s},"required":[%s]}`, properties, required)
	return provider.Tool{Name: name, Description: description, Parameters: json.RawMessage(schema.String())}
}

var workspaceTools = []provider.Tool{
	workspaceTool("search_workspace", "Search the current workspace for relevant document excerpts",
		`"query":{"type":"string"},"topK":{"type":"integer","minimum":1,"maximum":20}`, `"query"`),
	workspaceTool("list_folder", "List children in a workspace folder. Omit folderId to list the root",
		`"folderId":{"type":"integer"},"limit":{"type":"integer","maximum":200}`, ""),
	workspaceTool("get_document", "Read lines from a workspace document version",
		`"documentId":{"type":"integer"},"versionId":{"type":"integer"},"startLine":{"type":"integer"},"lineCount":{"type":"integer","maximum":500}`, `"documentId","versionId"`),
	workspaceTool("create_document", "Create a Markdown document in a workspace folder",
		`"parentFolderId":{"type":"integer"},"title":{"type":"string"},"content":{"type":"string"}`, `"parentFolderId","title","content"`),
	workspaceTool("update_document", "Replace the Markdown content, starting from the specified current version",
		`"documentId":{"type":"integer"},"expectedVersionId":{"type":"integer"},"content":{"type":"string"}`, `"documentId","expectedVersionId","content"`),
}

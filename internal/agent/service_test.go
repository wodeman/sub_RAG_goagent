package agent

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
)

func testStore(t *testing.T) (Store, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		db.Close()
	})
	return Store{DB: db}, mock
}

func runRows(status Status, sequence int64, tools string) *sqlmock.Rows {
	return sqlmock.NewRows(strings.Fields("run_id conversation_id workspace_id initiator_user_id status instruction allowed_tools lifecycle_sequence version created_at finished_at failure_code failure_message")).
		AddRow("run-1", "conv-1", int64(10), int64(20), int(status), "hello", tools, sequence, sequence, time.Unix(100, 0), nil, nil, nil)
}

type idCapture struct{ value *string }

func (i idCapture) Match(value driver.Value) bool {
	id, ok := value.(string)
	if ok {
		*i.value = id
	}
	return ok && id != ""
}

func TestConversationQueriesScopeHistoryToUser(t *testing.T) {
	store, mock := testStore(t)
	now := time.Unix(100, 0)
	mock.ExpectExec("INSERT INTO workspace_conversation").WithArgs(sqlmock.AnyArg(), 10, 20, "Title", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	c, err := store.CreateConversation(t.Context(), 10, 20, "Title")
	if err != nil || c.Title != "Title" || c.WorkspaceID != 10 || c.ID == "" {
		t.Fatalf("%+v %v", c, err)
	}
	mock.ExpectQuery("WHERE c.user_id=\\? ORDER BY").WithArgs(20).WillReturnRows(
		sqlmock.NewRows(strings.Fields("conversation workspace title created updated status")).AddRow("conv-1", 10, "hello", now, now, 1))
	list, err := store.Conversations(t.Context(), 20)
	if err != nil || len(list) != 1 || list[0].LatestStatus == nil || *list[0].LatestStatus != Running {
		t.Fatalf("%+v %v", list, err)
	}
	for _, user := range []int64{21, 20} {
		mock.ExpectQuery("FROM workspace_conversation WHERE conversation_id=").WithArgs("conv-1").WillReturnRows(
			sqlmock.NewRows(strings.Fields("conversation workspace user title created updated")).AddRow("conv-1", 10, 20, "Title", now, now))
		if user == 20 {
			mock.ExpectQuery("FROM agent_run WHERE conversation_id=").WithArgs("conv-1").WillReturnRows(runRows(Running, 1, "[]"))
		}
		detail, err := store.Conversation(t.Context(), "conv-1", user)
		if user == 21 && !errors.Is(err, ErrForbidden) {
			t.Fatalf("non-owner read: %v", err)
		}
		if user == 20 && (err != nil || len(detail.Runs) != 1 || detail.Messages == nil) {
			t.Fatalf("detail %+v %v", detail, err)
		}
	}
}

func TestStartTimeoutKeepsCommandAndReconcilesDurableEvents(t *testing.T) {
	store, mock := testStore(t)
	var runID, commandID string
	attempted := make(chan Command, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer integration" {
			t.Error("missing integration token")
		}
		switch {
		case r.URL.Path == "/internal/v1/runtime/commands":
			var cmd Command
			if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil {
				t.Error(err)
				return
			}
			attempted <- cmd
			<-r.Context().Done()
		case strings.HasSuffix(r.URL.Path, "/state"):
			w.WriteHeader(404)
		case strings.HasSuffix(r.URL.Path, "/reconcile"):
			json.NewEncoder(w).Encode(CommandState{ID: "start_run-1", RunID: "run-1", Decision: "ACCEPTED", Effect: "APPLIED"})
		case strings.HasSuffix(r.URL.Path, "/lifecycle-events"):
			if r.URL.Query().Get("afterSequence") != "0" {
				t.Error(r.URL.RawQuery)
			}
			json.NewEncoder(w).Encode(map[string]any{"integrationRunId": "run-1", "events": []LifecycleEvent{
				lifecycle("e2", "AgentRunSucceeded", 2), lifecycle("e1", "AgentRunStarted", 1),
			}})
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	service := Service{Store: store, Runtime: NewRuntime(server.URL, "integration", 100*time.Millisecond)}
	mock.ExpectBegin()
	mock.ExpectQuery("FROM workspace_conversation WHERE conversation_id=\\? FOR UPDATE").WithArgs("conv-1").
		WillReturnRows(sqlmock.NewRows(strings.Fields("conversation workspace user title created updated")).
			AddRow("conv-1", 10, 20, "Title", time.Now(), time.Now()))
	mock.ExpectQuery("FROM agent_run WHERE conversation_id=").WithArgs("conv-1").WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("INSERT INTO agent_run").WithArgs(idCapture{&runID}, "conv-1", 10, 20, "hello", sqlmock.AnyArg(), []byte(`["get_document"]`)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("UPDATE workspace_conversation").WithArgs("conv-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("FROM agent_run_command WHERE run_id=").WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("INSERT INTO agent_run_command").WithArgs(idCapture{&commandID}, sqlmock.AnyArg(), "StartRun", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectExec("UPDATE agent_run_command SET send_lease_until=").WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	_, err := service.Start(t.Context(), "conv-1", 20, StartInput{"hello", `{"workspaceId":999}`, `["get_document"]`})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected unknown, got %v", err)
	}
	select {
	case sent := <-attempted:
		if sent.ID != commandID || sent.ID != "start_"+runID || sent.RunID != runID || sent.Type != "StartRun" ||
			!strings.Contains(string(sent.Payload), `"allowedTools":["get_document"]`) {
			t.Fatalf("sent %+v", sent)
		}
	default:
		t.Fatal("command never reached runtime")
	}
	mock.ExpectQuery("FROM agent_run WHERE run_id=").WithArgs("run-1").WillReturnRows(runRows(Pending, 0, "[]"))
	mock.ExpectQuery("FROM agent_run_command WHERE run_id=").WithArgs("run-1").
		WillReturnRows(commandRows("start_run-1", "StartRun", "UNKNOWN", `{"instruction":"hello"}`))
	mock.ExpectExec("UPDATE agent_run_command SET send_lease_until=").WithArgs("run-1", "start_run-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE agent_run_command SET decision=").WithArgs("ACCEPTED", "start_run-1", "run-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	expectProjection(mock, lifecycle("e1", "AgentRunStarted", 1), Pending, 0, Running)
	expectProjection(mock, lifecycle("e2", "AgentRunSucceeded", 2), Running, 1, Succeeded)
	if err := service.Reconcile(t.Context(), "run-1", "", 20); err != nil {
		t.Fatal(err)
	}
}

func commandRows(id, kind, status, payload string) *sqlmock.Rows {
	return sqlmock.NewRows(strings.Fields("id kind issued payload decision")).
		AddRow(id, kind, "2026-12-10T00:00:00Z", []byte(payload), status)
}

func TestControlCommandStatesAndRuntimePayload(t *testing.T) {
	for _, test := range []struct {
		path, kind string
		status     Status
	}{
		{"continue", "ContinueRun", Incomplete}, {"PauseRun", "PauseRun", Running}, {"resume", "ResumeRun", Paused},
		{"steer", "SteerRun", Running}, {"cancel", "CancelRun", Pending},
	} {
		t.Run(test.kind, func(t *testing.T) {
			store, mock := testStore(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var cmd Command
				if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil {
					t.Error(err)
					return
				}
				if cmd.Type != test.kind || !json.Valid(cmd.Payload) || cmd.RunID != "run-1" || cmd.ConversationID != "conv-1" {
					t.Errorf("bad command: %+v", cmd)
				}
				var payload map[string]string
				json.Unmarshal(cmd.Payload, &payload)
				if payload["instruction"] != "line 1\nline 2" {
					t.Errorf("instruction: %q", payload["instruction"])
				}
				json.NewEncoder(w).Encode(Decision{ID: cmd.ID, RunID: cmd.RunID, Status: "ACCEPTED"})
			}))
			defer server.Close()
			s := Service{Store: store, Runtime: NewRuntime(server.URL, "integration", time.Second)}
			mock.ExpectBegin()
			mock.ExpectQuery("FROM agent_run WHERE run_id=\\? FOR UPDATE").WithArgs("run-1").WillReturnRows(runRows(test.status, 0, "[]"))
			mock.ExpectQuery("FROM agent_run_command").WithArgs("run-1").WillReturnError(sql.ErrNoRows)
			mock.ExpectExec("INSERT INTO agent_run_command").WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectCommit()
			mock.ExpectExec("UPDATE agent_run_command SET send_lease_until=").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectBegin()
			mock.ExpectExec("UPDATE agent_run_command").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()
			mock.ExpectQuery("FROM agent_run WHERE run_id=").WithArgs("run-1").WillReturnRows(runRows(test.status, 0, "[]"))
			run, err := s.Control(t.Context(), "conv-1", "run-1", 20, test.path, "line 1\nline 2")
			if err != nil || run.Status != test.status {
				t.Fatalf("ACK changed state: %+v %v", run, err)
			}
			mock.ExpectBegin()
			mock.ExpectQuery("FROM agent_run WHERE run_id=\\? FOR UPDATE").WithArgs("run-1").WillReturnRows(runRows(Succeeded, 2, "[]"))
			mock.ExpectRollback()
			if _, err := s.Control(t.Context(), "conv-1", "run-1", 20, test.path, ""); !errors.Is(err, ErrConflict) {
				t.Fatalf("terminal command: %v", err)
			}
		})
	}
}

func lifecycle(id, kind string, seq int64) LifecycleEvent {
	return LifecycleEvent{ID: id, RunID: "run-1", ConversationID: "conv-1", Type: kind, Sequence: seq, OccurredAt: time.Unix(100, 0).UTC()}
}

func expectProjection(mock sqlmock.Sqlmock, event LifecycleEvent, before Status, sequence int64, after Status) {
	mock.ExpectBegin()
	mock.ExpectQuery("FROM agent_run WHERE run_id=\\? FOR UPDATE").WithArgs(event.RunID).WillReturnRows(runRows(before, sequence, "[]"))
	mock.ExpectExec("INSERT INTO agent_run_lifecycle_event").WithArgs(event.ID, event.RunID, event.Sequence, event.Type).
		WillReturnResult(sqlmock.NewResult(1, 1))
	if !before.Terminal() && sequence < event.Sequence {
		mock.ExpectExec("UPDATE agent_run SET status=\\?,lifecycle_sequence=").WithArgs(int(after), event.Sequence, nil, nil, int(after),
			sqlmock.AnyArg(), event.RunID, sequence, int(before), event.Sequence).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	mock.ExpectCommit()
}

func TestLifecycleReceiptsSuppressDuplicatesAndOlderEvents(t *testing.T) {
	store, mock := testStore(t)
	service := Service{Store: store}
	frames, closeSub := service.Hub.subscribe("run-1")
	defer closeSub()
	later := lifecycle("later", "AgentRunSucceeded", 3)
	earlier := lifecycle("earlier", "AgentRunStarted", 1)
	expectProjection(mock, later, Running, 2, Succeeded)
	expectProjection(mock, earlier, Succeeded, 3, Running)
	mock.ExpectBegin()
	mock.ExpectQuery("FROM agent_run WHERE run_id=\\? FOR UPDATE").WithArgs("run-1").WillReturnRows(runRows(Succeeded, 3, "[]"))
	mock.ExpectExec("INSERT INTO agent_run_lifecycle_event").WithArgs("later", "run-1", 3, later.Type).
		WillReturnError(&mysql.MySQLError{Number: 1062})
	mock.ExpectQuery("SELECT run_id,sequence,event_type").WithArgs("later").
		WillReturnRows(sqlmock.NewRows(strings.Fields("run sequence kind")).AddRow("run-1", 3, later.Type))
	mock.ExpectCommit()
	for _, event := range []LifecycleEvent{later, earlier, later} {
		if err := service.Project(t.Context(), event); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case event := <-frames:
		if event.sequence != 3 || !event.terminal || !strings.Contains(event.body, `"status":"SUCCEEDED"`) {
			t.Fatal(event)
		}
	default:
		t.Fatal("missing lifecycle projection")
	}
	select {
	case event := <-frames:
		t.Fatalf("stale event was sent: %+v", event)
	default:
	}
}

func TestPermissionCallbackAndDecisionAreIdempotent(t *testing.T) {
	store, mock := testStore(t)
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d PermissionDecision
		if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
			t.Error(err)
			return
		}
		if r.URL.Path != "/internal/v1/runtime/runs/run-1/permissions/p1" || d.ResponseID != "first" || d.Decision != "allow" {
			t.Errorf("wrong permission: %s %+v", r.URL.Path, d)
		}
		w.Write([]byte(`{"accepted":true,"runId":"run-1"}`))
	}))
	defer runtime.Close()
	service := Service{Store: store, Runtime: NewRuntime(runtime.URL, "integration", time.Second)}
	events, closeSub := service.Hub.subscribe("run-1")
	defer closeSub()
	p := PermissionRequest{ID: "p1", RunID: "run-1", Tool: "create_document", CreatedAt: time.Now()}
	for i := range 2 {
		mock.ExpectQuery("FROM agent_run WHERE run_id=").WithArgs(p.RunID).WillReturnRows(runRows(Running, 1, "[]"))
		insert := mock.ExpectExec("INSERT INTO agent_run_permission_request").WithArgs(p.ID, p.RunID, p.Tool, nil)
		if i == 0 {
			insert.WillReturnResult(sqlmock.NewResult(1, 1))
		} else {
			insert.WillReturnError(&mysql.MySQLError{Number: 1062})
			mock.ExpectQuery("SELECT run_id,tool_name,description").WithArgs(p.ID).
				WillReturnRows(sqlmock.NewRows(strings.Fields("run tool description")).AddRow(p.RunID, p.Tool, nil))
		}
		if err := service.ReceivePermission(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	if len(events) != 1 {
		t.Fatalf("published %d permission frames", len(events))
	}
	for _, input := range []PermissionDecision{{"first", "allow"}, {"replacement", "allow"}, {"third", "deny"}} {
		mock.ExpectQuery("FROM agent_run WHERE run_id=").WithArgs(p.RunID).WillReturnRows(runRows(Running, 1, "[]"))
		mock.ExpectBegin()
		row := sqlmock.NewRows(strings.Fields("status response"))
		if input.ResponseID == "first" {
			row.AddRow(0, nil)
		} else {
			row.AddRow(1, "first")
		}
		mock.ExpectQuery("SELECT status,response_id").WithArgs(p.ID, p.RunID).WillReturnRows(row)
		if input.ResponseID == "first" {
			mock.ExpectExec("UPDATE agent_run_permission_request").WithArgs(1, "first", p.ID, p.RunID).WillReturnResult(sqlmock.NewResult(0, 1))
		}
		if input.Decision == "deny" {
			mock.ExpectRollback()
		} else {
			mock.ExpectCommit()
		}
		err := service.ResolvePermission(t.Context(), p.RunID, p.ID, 20, input)
		if input.Decision == "deny" {
			if !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

func TestAllCapabilitiesRequireStoredToolScope(t *testing.T) {
	store, mock := testStore(t)
	for _, name := range []string{"search_workspace", "list_folder", "get_document", "create_document", "update_document"} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			tools := map[string]Tool{name: func(_ context.Context, run Run, _ CapabilityRequest) (any, error) {
				calls++
				if run.UserID != 20 || run.WorkspaceID != 10 {
					t.Fatalf("model forged identity: %+v", run)
				}
				return map[string]any{"ok": true}, nil
			}}
			request := CapabilityRequest{"v1", "run-1", "call-1", name, []byte(`{"userId":999,"workspaceId":998}`)}
			for _, state := range []struct {
				status            Status
				allowed, expected string
			}{
				{Running, "[]", "DENIED"}, {Paused, `["` + name + `"]`, "DENIED"}, {Running, `["` + name + `"]`, "SUCCEEDED"},
			} {
				mock.ExpectQuery("FROM agent_run WHERE run_id=").WithArgs(request.RunID).WillReturnRows(runRows(state.status, 1, state.allowed))
				result := store.Invoke(t.Context(), request, tools)
				if result.Status != state.expected || result.Protocol != "v1" || result.RunID != request.RunID || result.CallID != request.CallID {
					t.Fatalf("bad result: %+v", result)
				}
			}
			if calls != 1 {
				t.Fatalf("capability called %d times", calls)
			}
		})
	}
}

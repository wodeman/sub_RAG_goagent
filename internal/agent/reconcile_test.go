package agent

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestReconcileResendsMissingUnknownCommandWithOriginalIdentity(t *testing.T) {
	store, mock := testStore(t)
	original := Command{ID: "cmd-1", RunID: "run-1", ConversationID: "conv-1", Type: "PauseRun", IssuedAt: "2026-12-10T00:00:00Z", Payload: []byte(`{"instruction":""}`)}
	var calls atomic.Int32
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch {
		case strings.HasSuffix(r.URL.Path, "/state"):
			json.NewEncoder(w).Encode(RuntimeState{RunID: "run-1", ConversationID: "conv-1"})
		case strings.HasSuffix(r.URL.Path, "/reconcile"):
			json.NewEncoder(w).Encode(CommandState{ID: original.ID, Status: "NOT_FOUND"})
		case strings.HasSuffix(r.URL.Path, "/commands"):
			var cmd Command
			if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil {
				t.Error(err)
				return
			}
			if cmd.ID != original.ID || cmd.RunID != original.RunID || cmd.Type != original.Type ||
				cmd.ConversationID != original.ConversationID || cmd.IssuedAt != original.IssuedAt || string(cmd.Payload) != string(original.Payload) {
				t.Errorf("resent command: %+v", cmd)
			}
			json.NewEncoder(w).Encode(Decision{ID: cmd.ID, RunID: cmd.RunID, Status: "ACCEPTED"})
		case strings.HasSuffix(r.URL.Path, "/lifecycle-events"):
			json.NewEncoder(w).Encode(map[string]any{"integrationRunId": "run-1", "events": []LifecycleEvent{}})
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer runtime.Close()
	s := Service{Store: store, Runtime: NewRuntime(runtime.URL, "integration", time.Second)}
	mock.ExpectQuery("FROM agent_run WHERE run_id=").WithArgs("run-1").WillReturnRows(runRows(Running, 1, "[]"))
	mock.ExpectQuery("FROM agent_run_command WHERE run_id=\\? AND command_id=").WithArgs("run-1", original.ID).
		WillReturnRows(commandRows(original.ID, original.Type, "UNKNOWN", string(original.Payload)))
	mock.ExpectExec("UPDATE agent_run_command SET send_lease_until=").WithArgs("run-1", original.ID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE agent_run_command SET decision=").WithArgs("ACCEPTED", original.ID, "run-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM agent_run WHERE run_id=").WithArgs("run-1").WillReturnRows(runRows(Running, 1, "[]"))
	if err := s.Reconcile(t.Context(), "run-1", original.ID, 20); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 4 {
		t.Fatalf("expected four runtime calls, got %d", calls.Load())
	}

	mock.ExpectExec("UPDATE agent_run_command SET send_lease_until=").WithArgs("run-1", original.ID).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT decision FROM agent_run_command").WithArgs("run-1", original.ID).
		WillReturnRows(sqlmock.NewRows([]string{"decision"}).AddRow("UNKNOWN"))
	if _, err := s.dispatch(t.Context(), original); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("active lease: %v", err)
	}
	if calls.Load() != 4 {
		t.Fatalf("active lease allowed another dispatch: %d calls", calls.Load())
	}
}

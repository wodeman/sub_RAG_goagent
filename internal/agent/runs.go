package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type Service struct {
	Store     Store
	Runtime   RuntimeClient
	InProcess RuntimeClient
	Hub       Hub
}

type StartInput struct {
	Instruction   string `json:"instruction"`
	ResourceScope string `json:"resourceScope"`
	AllowedTools  string `json:"allowedTools"`
}

func (s *Service) Start(ctx context.Context, conversation string, user int64, in StartInput) (Run, error) {
	if strings.TrimSpace(in.Instruction) == "" || len(in.Instruction) > 65535 {
		return Run{}, ErrInvalid
	}
	tools := []string{}
	if in.AllowedTools != "" && json.Unmarshal([]byte(in.AllowedTools), &tools) != nil {
		return Run{}, ErrInvalid
	}
	if tools == nil {
		tools = []string{}
	}
	var scope map[string]json.RawMessage
	if in.ResourceScope != "" && json.Unmarshal([]byte(in.ResourceScope), &scope) != nil {
		return Run{}, ErrInvalid
	}
	allowed, err := json.Marshal(tools)
	if err != nil {
		return Run{}, err
	}
	var cmd Command
	err = s.Store.transact(ctx, func(tx *sql.Tx) error {
		c, err := findConversation(ctx, tx, conversation, user, " FOR UPDATE")
		if err != nil {
			return err
		}
		existing, err := readRun(tx.QueryRowContext(ctx, runSelect+" WHERE conversation_id=? AND status<4 ORDER BY id DESC LIMIT 1 FOR UPDATE", conversation))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		run := existing
		if err == nil {
			if run.UserID != user || run.Status != Pending || run.Instruction != in.Instruction {
				return ErrConflict
			}
		} else {
			if scope == nil {
				scope = map[string]json.RawMessage{}
			}
			scope["workspaceId"] = json.RawMessage(fmt.Sprint(c.WorkspaceID))
			frozenScope, err := json.Marshal(scope)
			if err != nil {
				return err
			}
			run = Run{ID: newID("run_"), ConversationID: conversation, UserID: user, WorkspaceID: c.WorkspaceID, Instruction: in.Instruction, AllowedTools: allowed}
			_, err = tx.ExecContext(ctx, `INSERT INTO agent_run
    (run_id,conversation_id,workspace_id,initiator_user_id,status,instruction,resource_scope,allowed_tools)
    VALUES (?,?,?,?,0,?,?,?)`, run.ID, conversation, c.WorkspaceID, user, in.Instruction, frozenScope, allowed)
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "UPDATE workspace_conversation SET updated_at=NOW() WHERE conversation_id=?", conversation); err != nil {
				return err
			}
		}
		id := "start_" + run.ID
		saved, _, err := findCommand(ctx, tx, run, id)
		if err == nil {
			cmd = saved
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		frozen := run.AllowedTools
		if len(frozen) == 0 || string(frozen) == "null" {
			frozen = json.RawMessage("[]")
		}
		cmd, err = saveCommand(ctx, tx, run, id, "StartRun", map[string]any{
			"instruction": run.Instruction, "permissionMode": "default", "allowedTools": frozen,
		})
		return err
	})
	if err != nil {
		return Run{}, err
	}
	return s.dispatch(ctx, cmd)
}

func commandType(value string) string {
	switch strings.TrimSuffix(strings.ToLower(value), "run") {
	case "continue":
		return "ContinueRun"
	case "pause":
		return "PauseRun"
	case "resume":
		return "ResumeRun"
	case "steer":
		return "SteerRun"
	case "cancel":
		return "CancelRun"
	default:
		return ""
	}
}

func commandAllowed(kind string, status Status) bool {
	switch kind {
	case "ContinueRun":
		return status == Incomplete
	case "PauseRun", "SteerRun":
		return status == Running
	case "ResumeRun":
		return status == Paused
	case "CancelRun":
		return !status.Terminal()
	default:
		return false
	}
}

func (s *Service) Control(ctx context.Context, conversation, id string, user int64, action, instruction string) (Run, error) {
	kind := commandType(action)
	if kind == "" || len(instruction) > 65535 {
		return Run{}, ErrInvalid
	}
	var cmd Command
	err := s.Store.transact(ctx, func(tx *sql.Tx) error {
		run, err := readRun(tx.QueryRowContext(ctx, runSelect+" WHERE run_id=? FOR UPDATE", id))
		if err != nil {
			return err
		}
		if run.UserID != user || run.ConversationID != conversation {
			return ErrForbidden
		}
		if !commandAllowed(kind, run.Status) {
			return ErrConflict
		}
		saved, _, err := findCommand(ctx, tx, run, "")
		if err == nil && saved.Type == kind {
			var payload struct{ Instruction string }
			if err := json.Unmarshal(saved.Payload, &payload); err != nil {
				return err
			}
			if payload.Instruction == instruction {
				cmd = saved
				return nil
			}
		}
		if err == nil && saved.Type != "StartRun" {
			return ErrConflict
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		cmd, err = saveCommand(ctx, tx, run, newID("cmd_"), kind, map[string]string{"instruction": instruction})
		return err
	})
	if err != nil {
		return Run{}, err
	}
	return s.dispatch(ctx, cmd)
}

func saveCommand(ctx context.Context, tx *sql.Tx, run Run, id, kind string, payload any) (Command, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return Command{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	cmd := Command{ID: id, RunID: run.ID, ConversationID: run.ConversationID, Type: kind, IssuedAt: now, Payload: data}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_run_command
  (command_id,run_id,command_type,issued_at,payload) VALUES (?,?,?,?,?)`, id, run.ID, kind, now, data)
	return cmd, err
}

func findCommand(ctx context.Context, q reader, run Run, id string) (Command, string, error) {
	cmd := Command{RunID: run.ID, ConversationID: run.ConversationID}
	var status string
	var payload []byte
	query := `SELECT command_id,command_type,issued_at,payload,decision FROM agent_run_command WHERE run_id=?`
	args := []any{run.ID}
	if id == "" {
		query += " AND decision='UNKNOWN' ORDER BY id DESC LIMIT 1"
	} else {
		query += " AND command_id=?"
		args = append(args, id)
	}
	err := q.QueryRowContext(ctx, query, args...).Scan(&cmd.ID, &cmd.Type, &cmd.IssuedAt, &payload, &status)
	cmd.Payload = payload
	return cmd, status, err
}

func (s *Service) dispatch(ctx context.Context, cmd Command) (Run, error) {
	claimed, err := s.claimCommand(ctx, cmd, true)
	if err != nil {
		return Run{}, err
	}
	if !claimed {
		var decision string
		err := s.Store.DB.QueryRowContext(ctx, "SELECT decision FROM agent_run_command WHERE run_id=? AND command_id=?", cmd.RunID, cmd.ID).Scan(&decision)
		if err != nil {
			return Run{}, err
		}
		switch decision {
		case "ACCEPTED":
			return s.Store.Run(ctx, cmd.RunID)
		case "REJECTED":
			return Run{}, ErrRejected
		default:
			return Run{}, ErrUnavailable
		}
	}
	return s.sendClaimed(ctx, cmd)
}

func (s *Service) claimCommand(ctx context.Context, cmd Command, forDispatch bool) (bool, error) {
	query := `UPDATE agent_run_command SET send_lease_until=DATE_ADD(NOW(6), INTERVAL 15 SECOND)
	 WHERE run_id=? AND command_id=? AND (send_lease_until IS NULL OR send_lease_until<=NOW(6))`
	if forDispatch {
		query += " AND decision='UNKNOWN'"
	}
	result, err := s.Store.DB.ExecContext(ctx, query, cmd.RunID, cmd.ID)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

func (s *Service) sendClaimed(ctx context.Context, cmd Command) (Run, error) {
	runtime, err := s.runtimeFor(ctx, cmd.ConversationID)
	if err != nil {
		return Run{}, err
	}
	result, err := runtime.Send(ctx, cmd)
	if err != nil {
		return Run{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if err := s.recordDecision(ctx, cmd, result.Status, result.Reason, result.Message); err != nil {
		return Run{}, err
	}
	if result.Status == "REJECTED" {
		return Run{}, ErrRejected
	}
	return s.Store.Run(ctx, cmd.RunID)
}

func (s *Service) recordDecision(ctx context.Context, cmd Command, decision string, reason, message *string) error {
	return s.Store.transact(ctx, func(tx *sql.Tx) error {
		if decision == "REJECTED" && cmd.Type == "StartRun" {
			// A lifecycle callback may already have proved that the run started.
			_, err := tx.ExecContext(ctx, `UPDATE agent_run SET status=5,failure_code=?,failure_message=?,finished_at=NOW(),version=version+1
    WHERE run_id=? AND status=0 AND lifecycle_sequence=0`, limitText(reason, 64), limitText(message, 512), cmd.RunID)
			if err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE agent_run_command SET decision=IF(decision='UNKNOWN',?,decision),send_lease_until=NULL
		 WHERE command_id=? AND run_id=?`, decision, cmd.ID, cmd.RunID)
		return err
	})
}

func limitText(value *string, max int) *string {
	if value == nil || utf8.RuneCountInString(*value) <= max {
		return value
	}
	chars := []rune(*value)
	result := string(chars[:max])
	return &result
}

func (s *Service) Reconcile(ctx context.Context, id, commandID string, user int64) error {
	run, err := s.Store.OwnedRun(ctx, id, user)
	if err != nil || run.Status.Terminal() {
		return err
	}
	runtime, err := s.runtimeFor(ctx, run.ConversationID)
	if err != nil {
		return err
	}
	cmd, ack, err := findCommand(ctx, s.Store.DB, run, commandID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if errors.Is(err, sql.ErrNoRows) && commandID != "" {
		// Legacy Java controls have durable runtime decisions but no Workspace receipt.
		result, lookupErr := runtime.CommandState(ctx, commandID)
		if errors.Is(lookupErr, ErrRuntimeNotFound) || (lookupErr == nil && result.RunID != id) {
			return ErrNotFound
		}
		if lookupErr != nil || result.ID != commandID {
			return ErrUnavailable
		}
		cmd = Command{ID: commandID, RunID: id, ConversationID: run.ConversationID}
		ack = result.Decision
		err = nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		// The most recent acknowledged command may still lack a runtime effect.
		err = s.Store.DB.QueryRowContext(ctx, `SELECT command_id FROM agent_run_command WHERE run_id=?
   AND decision='ACCEPTED' ORDER BY id DESC LIMIT 1`, id).Scan(&commandID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			cmd, ack, err = findCommand(ctx, s.Store.DB, run, commandID)
			if err != nil {
				return err
			}
		}
	}
	state, stateErr := runtime.State(ctx, id)
	if stateErr == nil && (state.RunID != id || state.ConversationID != run.ConversationID) {
		return ErrUnavailable
	}
	if stateErr != nil && !errors.Is(stateErr, ErrRuntimeNotFound) {
		return ErrUnavailable
	}
	var effectErr error
	if cmd.ID != "" && cmd.Type != "" {
		claimed, err := s.claimCommand(ctx, cmd, false)
		if err != nil {
			return err
		}
		if !claimed {
			cmd.ID = ""
			effectErr = ErrUnavailable
		}
	}
	if cmd.ID != "" {
		result, err := runtime.Reconcile(ctx, cmd.ID)
		switch {
		case err != nil:
			effectErr = ErrUnavailable
		case result.ID == cmd.ID && result.Status == "NOT_FOUND":
			if ack == "UNKNOWN" {
				_, effectErr = s.sendClaimed(ctx, cmd)
			} else {
				effectErr = ErrUnavailable
			}
		case result.ID != cmd.ID || result.RunID != id:
			effectErr = ErrUnavailable
		case result.Decision == "REJECTED":
			effectErr = s.recordDecision(ctx, cmd, result.Decision, result.Reason, nil)
		case result.Decision == "ACCEPTED":
			effectErr = s.recordDecision(ctx, cmd, result.Decision, nil, nil)
			if effectErr == nil && result.Status != "" && result.Status != "SUPERSEDED" {
				effectErr = ErrUnavailable
			}
		default:
			effectErr = ErrUnavailable
		}
	}
	events, err := runtime.Lifecycle(ctx, id, run.Sequence)
	if err != nil {
		return ErrUnavailable
	}
	slices.SortStableFunc(events, func(a, b LifecycleEvent) int {
		if a.Sequence < b.Sequence {
			return -1
		}
		if a.Sequence > b.Sequence {
			return 1
		}
		return 0
	})
	for _, event := range events {
		if event.RunID != id || event.ConversationID != run.ConversationID {
			return ErrUnavailable
		}
		if err := s.Project(ctx, event); err != nil {
			return err
		}
	}
	return effectErr
}

package agent

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

type LifecycleEvent struct {
	ID             string    `json:"eventId"`
	RunID          string    `json:"workspaceRunId"`
	ConversationID string    `json:"conversationId"`
	Type           string    `json:"type"`
	Sequence       int64     `json:"sequence"`
	OccurredAt     time.Time `json:"occurredAt"`
	Payload        struct {
		FailureCode    *string `json:"failureCode"`
		FailureMessage *string `json:"failureMessage"`
	} `json:"payload"`
}

func lifecycleStatus(kind string) (Status, bool) {
	switch kind {
	case "AgentRunStarted", "AgentRunResumed", "AgentRunContinued":
		return Running, true
	case "AgentRunPaused":
		return Paused, true
	case "AgentRunIncomplete":
		return Incomplete, true
	case "AgentRunSucceeded":
		return Succeeded, true
	case "AgentRunFailed":
		return Failed, true
	case "AgentRunCancelled":
		return Cancelled, true
	default:
		return Pending, false
	}
}

func validText(value string, limit int) bool {
	return strings.TrimSpace(value) != "" && utf8.RuneCountInString(value) <= limit
}

func (s *Service) Project(ctx context.Context, event LifecycleEvent) error {
	return s.ProjectWith(ctx, event, nil)
}

// ProjectWith commits the runtime event and the Workspace projection together.
// The hook runs before locking the run, in conversation-to-run lock order.
func (s *Service) ProjectWith(ctx context.Context, event LifecycleEvent, persist func(*sql.Tx) error) error {
	target, ok := lifecycleStatus(event.Type)
	if !ok || !validText(event.ID, 128) || !validText(event.RunID, 64) ||
		!validText(event.ConversationID, 64) || event.Sequence < 1 || event.OccurredAt.IsZero() {
		return ErrInvalid
	}
	var projected bool
	err := s.Store.transact(ctx, func(tx *sql.Tx) error {
		if persist != nil {
			if err := persist(tx); err != nil {
				return err
			}
		}
		run, err := readRun(tx.QueryRowContext(ctx, runSelect+" WHERE run_id=? FOR UPDATE", event.RunID))
		if err != nil {
			return err
		}
		if run.ConversationID != event.ConversationID {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO agent_run_lifecycle_event(event_id,run_id,sequence,event_type)
   VALUES (?,?,?,?)`, event.ID, event.RunID, event.Sequence, event.Type)
		if duplicate(err) {
			var runID, kind string
			var sequence int64
			err = tx.QueryRowContext(ctx, `SELECT run_id,sequence,event_type FROM agent_run_lifecycle_event WHERE event_id=?`,
				event.ID).Scan(&runID, &sequence, &kind)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrConflict
			}
			if err != nil {
				return err
			}
			if runID != event.RunID || sequence != event.Sequence || kind != event.Type {
				return ErrConflict
			}
			return nil
		}
		if err != nil {
			return err
		}
		if event.Sequence <= run.Sequence || run.Status.Terminal() {
			return nil
		}
		var finished *time.Time
		var code, message *string
		if target.Terminal() {
			now := time.Now()
			finished = &now
		}
		if target == Failed {
			code = limitText(event.Payload.FailureCode, 64)
			message = limitText(event.Payload.FailureMessage, 512)
		}
		result, err := tx.ExecContext(ctx, `UPDATE agent_run SET status=?,lifecycle_sequence=?,failure_code=?,failure_message=?,
   started_at=CASE WHEN ?=1 THEN COALESCE(started_at,NOW()) ELSE started_at END,finished_at=?,version=version+1
   WHERE run_id=? AND version=? AND status=? AND lifecycle_sequence<?`,
			target, event.Sequence, code, message, target, finished, run.ID, run.Version, run.Status, event.Sequence)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		projected = affected == 1
		return err
	})
	if err == nil && projected {
		s.Hub.publish(event.RunID, lifecycleFrame(event.RunID, event.ID, event.Sequence, target, event.OccurredAt, event.Payload.FailureCode, event.Payload.FailureMessage))
	}
	return err
}

type PermissionRequest struct {
	RunID       string    `json:"integrationRunId"`
	ID          string    `json:"requestId"`
	Tool        string    `json:"toolName"`
	Description *string   `json:"description"`
	CreatedAt   time.Time `json:"createdAt"`
}

func (s *Service) ReceivePermission(ctx context.Context, p PermissionRequest) error {
	if !validText(p.ID, 64) || !validText(p.RunID, 64) || !validText(p.Tool, 128) ||
		(p.Description != nil && utf8.RuneCountInString(*p.Description) > 1024) || p.CreatedAt.IsZero() {
		return ErrInvalid
	}
	if _, err := s.Store.Run(ctx, p.RunID); err != nil {
		return err
	}
	_, err := s.Store.DB.ExecContext(ctx, `INSERT INTO agent_run_permission_request(request_id,run_id,tool_name,description,status)
  VALUES (?,?,?,?,0)`, p.ID, p.RunID, p.Tool, p.Description)
	if duplicate(err) {
		var run, tool string
		var description *string
		err = s.Store.DB.QueryRowContext(ctx, `SELECT run_id,tool_name,description FROM agent_run_permission_request
   WHERE request_id=?`, p.ID).Scan(&run, &tool, &description)
		if err != nil {
			return err
		}
		if run != p.RunID || tool != p.Tool ||
			((description == nil) != (p.Description == nil)) || (description != nil && *description != *p.Description) {
			return ErrConflict
		}
		return nil
	}
	if err == nil {
		s.Hub.publish(p.RunID, permissionFrame(p))
	}
	return err
}

func (s Store) pendingPermissions(ctx context.Context, id string) ([]PermissionRequest, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT request_id,tool_name,description,created_at FROM agent_run_permission_request
  WHERE run_id=? AND status=0 ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []PermissionRequest
	for rows.Next() {
		p := PermissionRequest{RunID: id}
		if err := rows.Scan(&p.ID, &p.Tool, &p.Description, &p.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, p)
	}
	return result, rows.Err()
}

func (s *Service) ResolvePermission(ctx context.Context, id, request string, user int64, decision PermissionDecision) error {
	if !validText(decision.ResponseID, 128) || !validText(request, 64) {
		return ErrInvalid
	}
	desired := 1
	switch decision.Decision {
	case "allow":
	case "deny":
		desired = 2
	default:
		return ErrInvalid
	}
	run, err := s.Store.OwnedRun(ctx, id, user)
	if err != nil {
		return err
	}
	runtime, err := s.runtimeFor(ctx, run.ConversationID)
	if err != nil {
		return err
	}
	err = s.Store.transact(ctx, func(tx *sql.Tx) error {
		var status int
		var response sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT status,response_id FROM agent_run_permission_request
   WHERE request_id=? AND run_id=? FOR UPDATE`, request, id).Scan(&status, &response)
		if err != nil {
			return notFound(err)
		}
		if status == 0 {
			_, err = tx.ExecContext(ctx, `UPDATE agent_run_permission_request SET status=?,response_id=?,resolved_at=NOW()
    WHERE request_id=? AND run_id=? AND status=0`, desired, decision.ResponseID, request, id)
			return err
		}
		if status != desired {
			return ErrConflict
		}
		decision.ResponseID = response.String
		return nil
	})
	if err != nil {
		return err
	}
	accepted, err := runtime.Permission(ctx, id, request, decision)
	if err != nil {
		return ErrUnavailable
	}
	if !accepted {
		return ErrRejected
	}
	return nil
}

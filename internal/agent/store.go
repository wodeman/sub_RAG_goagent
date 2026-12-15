package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
)

var (
	ErrNotFound    = errors.New("agent resource not found")
	ErrForbidden   = errors.New("agent resource access denied")
	ErrConflict    = errors.New("agent operation conflicts with current state")
	ErrInvalid     = errors.New("invalid agent request")
	ErrUnavailable = errors.New("runtime result is unknown")
	ErrRejected    = errors.New("runtime rejected the request")
)

type Status int

const (
	Pending Status = iota
	Running
	Paused
	Incomplete
	Succeeded
	Failed
	Cancelled
)

func (s Status) String() string {
	names := [...]string{"PENDING", "RUNNING", "PAUSED", "INCOMPLETE", "SUCCEEDED", "FAILED", "CANCELLED"}
	if s < 0 || int(s) >= len(names) {
		return "UNKNOWN"
	}
	return names[s]
}

func (s Status) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }
func (s Status) Terminal() bool               { return s >= Succeeded }

type Run struct {
	ID             string          `json:"runId"`
	ConversationID string          `json:"conversationId"`
	WorkspaceID    int64           `json:"workspaceId"`
	UserID         int64           `json:"-"`
	Status         Status          `json:"status"`
	Instruction    string          `json:"instruction"`
	AllowedTools   json.RawMessage `json:"-"`
	Sequence       int64           `json:"-"`
	Version        int64           `json:"-"`
	CreatedAt      time.Time       `json:"createdAt"`
	FinishedAt     *time.Time      `json:"finishedAt"`
	FailureCode    *string         `json:"failureCode"`
	FailureMessage *string         `json:"failureMessage"`
}

type Conversation struct {
	ID           string    `json:"conversationId"`
	WorkspaceID  int64     `json:"workspaceId"`
	Title        string    `json:"title"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
	LatestStatus *Status   `json:"latestRunStatus,omitempty"`
}

type ConversationDetail struct {
	Conversation
	Runs        []Run     `json:"runs"`
	Messages    []Message `json:"messages"`
	StreamAfter *int64    `json:"streamAfter,omitempty"`
}

type Store struct {
	DB                  *sql.DB
	NewConversationMode string
}

type scanner interface{ Scan(...any) error }

type reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func newID(prefix string) string {
	id := uuid.New()
	return prefix + id.String()
}

func (s Store) transact(ctx context.Context, action func(*sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := action(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func duplicate(err error) bool {
	var mysqlError *mysql.MySQLError
	return errors.As(err, &mysqlError) && mysqlError.Number == 1062
}

const runSelect = `SELECT run_id,conversation_id,workspace_id,initiator_user_id,status,instruction,
 allowed_tools,lifecycle_sequence,version,created_at,finished_at,failure_code,failure_message FROM agent_run`

func readRun(row scanner) (Run, error) {
	var run Run
	var tools []byte
	err := row.Scan(&run.ID, &run.ConversationID, &run.WorkspaceID, &run.UserID, &run.Status, &run.Instruction,
		&tools, &run.Sequence, &run.Version, &run.CreatedAt, &run.FinishedAt, &run.FailureCode, &run.FailureMessage)
	run.AllowedTools = tools
	return run, notFound(err)
}

func (s Store) Run(ctx context.Context, id string) (Run, error) {
	return readRun(s.DB.QueryRowContext(ctx, runSelect+" WHERE run_id=?", id))
}

func (s Store) OwnedRun(ctx context.Context, id string, user int64) (Run, error) {
	run, err := s.Run(ctx, id)
	if err == nil && run.UserID != user {
		err = ErrForbidden
	}
	return run, err
}

func (s Store) CreateConversation(ctx context.Context, workspace, user int64, title string) (Conversation, error) {
	now := time.Now().Truncate(time.Second)
	c := Conversation{ID: newID("conversation_"), WorkspaceID: workspace, Title: title, CreatedAt: now, UpdatedAt: now}
	if s.NewConversationMode != "" {
		_, err := s.DB.ExecContext(ctx, `INSERT INTO workspace_conversation
 (conversation_id,workspace_id,user_id,title,created_at,updated_at,runtime_mode) VALUES (?,?,?,?,?,?,?)`, c.ID, workspace, user, title, now, now, s.NewConversationMode)
		return c, err
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO workspace_conversation
  (conversation_id,workspace_id,user_id,title,created_at,updated_at) VALUES (?,?,?,?,?,?)`, c.ID, workspace, user, title, now, now)
	return c, err
}

func findConversation(ctx context.Context, q reader, id string, user int64, suffix string) (Conversation, error) {
	var c Conversation
	var owner int64
	err := q.QueryRowContext(ctx, `SELECT conversation_id,workspace_id,user_id,COALESCE(title,''),created_at,updated_at
  FROM workspace_conversation WHERE conversation_id=?`+suffix, id).
		Scan(&c.ID, &c.WorkspaceID, &owner, &c.Title, &c.CreatedAt, &c.UpdatedAt)
	if err == nil && owner != user {
		err = ErrForbidden
	}
	return c, notFound(err)
}

func (s Store) Conversations(ctx context.Context, user int64) ([]Conversation, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT c.conversation_id,c.workspace_id,
 CASE WHEN TRIM(r.instruction)<>'' THEN r.instruction ELSE COALESCE(c.title,'') END,c.created_at,c.updated_at,r.status
 FROM workspace_conversation c LEFT JOIN agent_run r ON r.id=
 (SELECT MAX(latest.id) FROM agent_run latest WHERE latest.conversation_id=c.conversation_id)
 WHERE c.user_id=? ORDER BY c.updated_at DESC,c.id DESC LIMIT 50`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Conversation{}
	for rows.Next() {
		var c Conversation
		if err := rows.Scan(&c.ID, &c.WorkspaceID, &c.Title, &c.CreatedAt, &c.UpdatedAt, &c.LatestStatus); err != nil {
			return nil, err
		}
		result = append(result, c)
	}
	return result, rows.Err()
}

func (s Store) Conversation(ctx context.Context, id string, user int64) (ConversationDetail, error) {
	c, err := findConversation(ctx, s.DB, id, user, "")
	if err != nil {
		return ConversationDetail{}, err
	}
	result := ConversationDetail{Conversation: c, Runs: []Run{}, Messages: []Message{}}
	rows, err := s.DB.QueryContext(ctx, runSelect+" WHERE conversation_id=? ORDER BY id", id)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		run, err := readRun(rows)
		if err != nil {
			return result, err
		}
		result.Runs = append(result.Runs, run)
	}
	return result, rows.Err()
}

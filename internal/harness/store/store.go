package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type Event struct {
	SessionID, RunID, Key, Type string
	Seq                         int64
	Payload                     json.RawMessage
	CreatedAt                   time.Time
}

type Checkpoint struct {
	SessionID       string
	CompactUptoSeq  int64
	KeyFactSnapshot json.RawMessage
	Summary         string
	TokenSaved      int64
}

type MemoryRef struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
}

type MemoryScope struct{ UserID, WorkspaceID int64 }

type MemoryItem struct {
	MemoryScope
	ID           string
	Status       string
	Version      int64
	SupersededBy *string
	Content      string
}

var (
	ErrVersionConflict    = errors.New("memory version conflict")
	ErrCheckpointConflict = errors.New("compaction checkpoint advanced")
)

type Store interface {
	Append(context.Context, Event) (event Event, inserted bool, err error)
	AppendTx(context.Context, *sql.Tx, Event) (event Event, inserted bool, err error)
	Event(context.Context, string, string) (Event, error)
	Events(context.Context, string, string, int64, int) ([]Event, error)
	ContextEvents(context.Context, string, int64, int) ([]Event, error)
	AdvanceCheckpoint(context.Context, int64, Checkpoint) error
	LatestCheckpoint(context.Context, string) (Checkpoint, error)
	CreateMemory(context.Context, MemoryItem) error
	Memory(context.Context, MemoryScope, string) (MemoryItem, error)
	UpdateMemory(context.Context, MemoryItem) error
	DeleteMemory(context.Context, MemoryScope, string, int64) error
}

type MySQL struct{ DB *sql.DB }

var _ Store = MySQL{}

const eventColumns = "session_id,seq,event_key,run_id,event_type,payload,created_at"

func readEvent(row interface{ Scan(...any) error }) (Event, error) {
	var event Event
	var raw []byte
	err := row.Scan(&event.SessionID, &event.Seq, &event.Key, &event.RunID, &event.Type, &raw, &event.CreatedAt)
	event.Payload = raw
	return event, err
}

func (s MySQL) Append(ctx context.Context, event Event) (Event, bool, error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return Event{}, false, err
	}
	defer tx.Rollback()
	saved, inserted, err := s.AppendTx(ctx, tx, event)
	if err != nil {
		return Event{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Event{}, false, err
	}
	return saved, inserted, nil
}

func (s MySQL) AppendTx(ctx context.Context, tx *sql.Tx, event Event) (Event, bool, error) {
	var last int64
	err := tx.QueryRowContext(ctx, "SELECT last_event_seq FROM workspace_conversation WHERE conversation_id=? FOR UPDATE", event.SessionID).Scan(&last)
	if err != nil {
		return Event{}, false, err
	}
	existing, err := readEvent(tx.QueryRowContext(ctx, "SELECT "+eventColumns+" FROM harness_session_event WHERE session_id=? AND event_key=?", event.SessionID, event.Key))
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Event{}, false, err
	}
	event.Seq = last + 1
	event.CreatedAt = time.Now().UTC().Truncate(time.Microsecond)
	_, err = tx.ExecContext(ctx, "INSERT INTO harness_session_event ("+eventColumns+") VALUES (?,?,?,?,?,?,?)",
		event.SessionID, event.Seq, event.Key, event.RunID, event.Type, []byte(event.Payload), event.CreatedAt)
	if err != nil {
		return Event{}, false, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE workspace_conversation SET last_event_seq=?,updated_at=updated_at WHERE conversation_id=?", event.Seq, event.SessionID)
	if err != nil {
		return Event{}, false, err
	}
	return event, true, nil
}

func (s MySQL) Event(ctx context.Context, session, key string) (Event, error) {
	return readEvent(s.DB.QueryRowContext(ctx, "SELECT "+eventColumns+" FROM harness_session_event WHERE session_id=? AND event_key=?", session, key))
}

func (s MySQL) Events(ctx context.Context, session, run string, after int64, limit int) ([]Event, error) {
	query := "SELECT " + eventColumns + " FROM harness_session_event WHERE session_id=? AND seq>?"
	args := []any{session, after}
	if run != "" {
		query += " AND run_id=?"
		args = append(args, run)
	}
	return s.readEvents(ctx, query, args, limit)
}

func (s MySQL) ContextEvents(ctx context.Context, session string, after int64, limit int) ([]Event, error) {
	return s.readEvents(ctx,
		"SELECT "+eventColumns+" FROM harness_session_event WHERE session_id=? AND seq>? AND event_type IN ('message','steer_message')",
		[]any{session, after}, limit)
}

func (s MySQL) readEvents(ctx context.Context, query string, args []any, limit int) ([]Event, error) {
	rows, err := s.DB.QueryContext(ctx, query+" ORDER BY seq LIMIT ?", append(args, max(1, min(1000, limit)))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Event
	for rows.Next() {
		event, err := readEvent(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, event)
	}
	return result, rows.Err()
}

func (s MySQL) AdvanceCheckpoint(ctx context.Context, base int64, cp Checkpoint) error {
	if cp.CompactUptoSeq <= base {
		return ErrCheckpointConflict
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var last, current int64
	if err := tx.QueryRowContext(ctx, "SELECT last_event_seq FROM workspace_conversation WHERE conversation_id=? FOR UPDATE", cp.SessionID).Scan(&last); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(compact_upto_seq),0) FROM harness_compaction_checkpoint WHERE session_id=?", cp.SessionID).Scan(&current); err != nil {
		return err
	}
	if current != base || cp.CompactUptoSeq > last {
		return ErrCheckpointConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO harness_compaction_checkpoint
        (session_id,compact_upto_seq,key_fact_snapshot,summary,token_saved) VALUES (?,?,?,?,?)`,
		cp.SessionID, cp.CompactUptoSeq, []byte(cp.KeyFactSnapshot), cp.Summary, cp.TokenSaved)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s MySQL) LatestCheckpoint(ctx context.Context, session string) (Checkpoint, error) {
	cp := Checkpoint{SessionID: session}
	var raw []byte
	err := s.DB.QueryRowContext(ctx, `SELECT compact_upto_seq,key_fact_snapshot,summary,token_saved
        FROM harness_compaction_checkpoint WHERE session_id=? ORDER BY compact_upto_seq DESC LIMIT 1`, session).
		Scan(&cp.CompactUptoSeq, &raw, &cp.Summary, &cp.TokenSaved)
	cp.KeyFactSnapshot = raw
	return cp, err
}

func (s MySQL) CreateMemory(ctx context.Context, item MemoryItem) error {
	if item.Status == "" {
		item.Status = "ACTIVE"
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO harness_memory_item
        (user_id,workspace_id,memory_id,status,superseded_by,content) VALUES (?,?,?,?,?,?)`,
		item.UserID, item.WorkspaceID, item.ID, item.Status, item.SupersededBy, item.Content)
	return err
}

func (s MySQL) Memory(ctx context.Context, scope MemoryScope, id string) (MemoryItem, error) {
	item := MemoryItem{MemoryScope: scope, ID: id}
	err := s.DB.QueryRowContext(ctx, `SELECT status,version,superseded_by,content FROM harness_memory_item
        WHERE user_id=? AND workspace_id=? AND memory_id=?`, scope.UserID, scope.WorkspaceID, id).
		Scan(&item.Status, &item.Version, &item.SupersededBy, &item.Content)
	return item, err
}

func (s MySQL) UpdateMemory(ctx context.Context, item MemoryItem) error {
	return checkVersion(s.DB.ExecContext(ctx, `UPDATE harness_memory_item
        SET status=?,superseded_by=?,content=?,version=version+1
        WHERE user_id=? AND workspace_id=? AND memory_id=? AND version=? AND status='ACTIVE' AND ?<>'DELETED'`,
		item.Status, item.SupersededBy, item.Content, item.UserID, item.WorkspaceID, item.ID, item.Version, item.Status))
}

func MemoryContentID(content string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(content)))
	return hex.EncodeToString(sum[:])
}

// PreserveMemoryTombstone keeps deduplication effective for older rows that
// used arbitrary IDs. It must run in the same transaction as body erasure.
func PreserveMemoryTombstone(ctx context.Context, tx *sql.Tx, scope MemoryScope, id, content string) error {
	hash := MemoryContentID(content)
	if content == "" || hash == id {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO harness_memory_item (user_id,workspace_id,memory_id,status,content)
		VALUES (?,?,?,'DELETED','') ON DUPLICATE KEY UPDATE memory_id=memory_id`,
		scope.UserID, scope.WorkspaceID, hash)
	return err
}

func (s MySQL) DeleteMemory(ctx context.Context, scope MemoryScope, id string, version int64) error {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var content string
	err = tx.QueryRowContext(ctx, `SELECT content FROM harness_memory_item
	WHERE user_id=? AND workspace_id=? AND memory_id=? AND version=? AND status<>'DELETED' FOR UPDATE`,
		scope.UserID, scope.WorkspaceID, id, version).Scan(&content)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrVersionConflict
	}
	if err != nil {
		return err
	}
	if err := PreserveMemoryTombstone(ctx, tx, scope, id, content); err != nil {
		return err
	}
	if err := checkVersion(tx.ExecContext(ctx, `UPDATE harness_memory_item SET status='DELETED',content='',version=version+1
		WHERE user_id=? AND workspace_id=? AND memory_id=? AND version=?`, scope.UserID, scope.WorkspaceID, id, version)); err != nil {
		return err
	}
	return tx.Commit()
}

func checkVersion(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return ErrVersionConflict
	}
	return err
}

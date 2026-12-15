package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
)

const (
	Remember   = "remember"
	Supersede  = "supersede_memory"
	Invalidate = "invalidate_memory"
	Delete     = "delete_memory"
)

var ErrTombstone = errors.New("memory content already has a tombstone")
var ErrInvalid = errors.New("invalid memory arguments")

type Manager struct{ DB *sql.DB }

func (m Manager) Candidates(ctx context.Context, scope store.MemoryScope) ([]store.MemoryRef, error) {
	rows, err := m.DB.QueryContext(ctx, `SELECT memory_id,version FROM harness_memory_item
	WHERE user_id=? AND workspace_id=? AND status='ACTIVE' ORDER BY memory_id LIMIT 32`, scope.UserID, scope.WorkspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []store.MemoryRef
	for rows.Next() {
		var ref store.MemoryRef
		if err := rows.Scan(&ref.ID, &ref.Version); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}

// Recheck matches the exact versions in one statement and returns current bodies.
func (m Manager) Recheck(ctx context.Context, scope store.MemoryScope, refs []store.MemoryRef) (map[store.MemoryRef]string, error) {
	verified := make(map[store.MemoryRef]string, len(refs))
	if len(refs) == 0 {
		return verified, nil
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		return nil, err
	}
	rows, err := m.DB.QueryContext(ctx, `SELECT m.memory_id,m.version,m.content
	FROM JSON_TABLE(?, '$[*]' COLUMNS (id VARCHAR(64) PATH '$.id', version BIGINT PATH '$.version')) AS candidate
	JOIN harness_memory_item m ON m.memory_id=CONVERT(candidate.id USING utf8mb4) COLLATE utf8mb4_bin
	AND m.version=candidate.version
	WHERE m.user_id=? AND m.workspace_id=? AND m.status='ACTIVE'`, raw, scope.UserID, scope.WorkspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref store.MemoryRef
		var content string
		if err := rows.Scan(&ref.ID, &ref.Version, &content); err != nil {
			return nil, err
		}
		verified[ref] = content
	}
	return verified, rows.Err()
}

type arguments struct {
	ID      string `json:"memory_id"`
	Version int64  `json:"version"`
	Content string `json:"content"`
}

func IntroducedRef(call provider.Call) (store.MemoryRef, bool) {
	if call.Function.Name != Remember && call.Function.Name != Supersede {
		return store.MemoryRef{}, false
	}
	var args arguments
	if json.Unmarshal([]byte(call.Function.Arguments), &args) != nil || strings.TrimSpace(args.Content) == "" {
		return store.MemoryRef{}, false
	}
	return store.MemoryRef{ID: store.MemoryContentID(args.Content), Version: 1}, true
}

type result struct {
	ID           string           `json:"memory_id"`
	Version      int64            `json:"version"`
	Status       string           `json:"status"`
	SupersededBy *store.MemoryRef `json:"superseded_by,omitempty"`
}

func (m Manager) Apply(ctx context.Context, scope store.MemoryScope, operation string, raw json.RawMessage) (any, error) {
	var args arguments
	if json.Unmarshal(raw, &args) != nil || scope.UserID <= 0 || scope.WorkspaceID <= 0 {
		return nil, ErrInvalid
	}
	args.Content = strings.TrimSpace(args.Content)
	switch operation {
	case Remember, Supersede:
		if args.Content == "" || len(args.Content) > 4096 {
			return nil, ErrInvalid
		}
	case Invalidate, Delete:
	default:
		return nil, ErrInvalid
	}
	if operation != Remember && (args.ID == "" || len(args.ID) > 64 || args.Version <= 0) {
		return nil, ErrInvalid
	}

	tx, err := m.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var out result
	if operation == Remember {
		out, err = remember(ctx, tx, scope, args.Content, false)
	} else {
		out, err = change(ctx, tx, scope, operation, args)
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func remember(ctx context.Context, tx *sql.Tx, scope store.MemoryScope, content string, fresh bool) (result, error) {
	id := store.MemoryContentID(content)
	// Earlier store clients could assign their own IDs.
	rows, err := tx.QueryContext(ctx, `SELECT memory_id,version,status FROM harness_memory_item
	WHERE user_id=? AND workspace_id=? AND memory_id<>? AND BINARY REGEXP_REPLACE(content, '^[[:space:]]+|[[:space:]]+$', '')=BINARY ?
	ORDER BY memory_id FOR UPDATE`, scope.UserID, scope.WorkspaceID, id, content)
	if err != nil {
		return result{}, err
	}
	var legacy result
	for rows.Next() {
		var prior result
		if err := rows.Scan(&prior.ID, &prior.Version, &prior.Status); err != nil {
			rows.Close()
			return result{}, err
		}
		if prior.Status != "ACTIVE" {
			rows.Close()
			return result{}, ErrTombstone
		}
		legacy = prior
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return result{}, err
	}
	if legacy.ID != "" {
		if fresh {
			return result{}, store.ErrVersionConflict
		}
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM harness_memory_item
		WHERE user_id=? AND workspace_id=? AND memory_id=? FOR UPDATE`, scope.UserID, scope.WorkspaceID, id).Scan(&status)
		if err == nil && status != "ACTIVE" {
			return result{}, ErrTombstone
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return result{}, err
		}
		return legacy, nil
	}

	const insert = `INSERT INTO harness_memory_item (user_id,workspace_id,memory_id,content) VALUES (?,?,?,?)`
	if fresh {
		_, err = tx.ExecContext(ctx, insert, scope.UserID, scope.WorkspaceID, id, content)
		if err == nil {
			return result{ID: id, Version: 1, Status: "ACTIVE"}, nil
		}
		var duplicate *mysql.MySQLError
		if !errors.As(err, &duplicate) || duplicate.Number != 1062 {
			return result{}, err
		}
	} else if _, err := tx.ExecContext(ctx, insert+" ON DUPLICATE KEY UPDATE memory_id=memory_id",
		scope.UserID, scope.WorkspaceID, id, content); err != nil {
		return result{}, err
	}

	out := result{ID: id}
	err = tx.QueryRowContext(ctx, `SELECT version,status FROM harness_memory_item
	WHERE user_id=? AND workspace_id=? AND memory_id=? FOR UPDATE`, scope.UserID, scope.WorkspaceID, id).
		Scan(&out.Version, &out.Status)
	if err == nil {
		if out.Status != "ACTIVE" {
			err = ErrTombstone
		} else if fresh {
			err = store.ErrVersionConflict
		}
	}
	return out, err
}

func change(ctx context.Context, tx *sql.Tx, scope store.MemoryScope, operation string, args arguments) (result, error) {
	out := result{ID: args.ID, Version: args.Version + 1}
	var content string
	var version int64
	var next *string
	err := tx.QueryRowContext(ctx, `SELECT status,version,content,superseded_by FROM harness_memory_item
	WHERE user_id=? AND workspace_id=? AND memory_id=? FOR UPDATE`, scope.UserID, scope.WorkspaceID, args.ID).
		Scan(&out.Status, &version, &content, &next)
	if errors.Is(err, sql.ErrNoRows) {
		return result{}, store.ErrVersionConflict
	}
	if err != nil {
		return result{}, err
	}
	switch operation {
	case Supersede:
		if store.MemoryContentID(args.Content) == store.MemoryContentID(content) {
			return result{}, ErrInvalid
		}
		if out.Status == "SUPERSEDED" && version == out.Version && next != nil {
			var replacement string
			err := tx.QueryRowContext(ctx, `SELECT content FROM harness_memory_item WHERE user_id=? AND workspace_id=? AND memory_id=?`,
				scope.UserID, scope.WorkspaceID, *next).Scan(&replacement)
			if err == nil && (*next == store.MemoryContentID(args.Content) || replacement == args.Content) {
				out.SupersededBy = &store.MemoryRef{ID: *next, Version: 1}
				return out, nil
			}
		}
		if out.Status != "ACTIVE" || version != args.Version {
			return result{}, store.ErrVersionConflict
		}
		replacement, err := remember(ctx, tx, scope, args.Content, true)
		if err != nil {
			return result{}, err
		}
		next, out.Status = &replacement.ID, "SUPERSEDED"
		out.SupersededBy = &store.MemoryRef{ID: replacement.ID, Version: replacement.Version}
	case Invalidate:
		if out.Status == "INVALIDATED" && version == out.Version {
			return out, nil
		}
		if out.Status != "ACTIVE" || version != args.Version {
			return result{}, store.ErrVersionConflict
		}
		out.Status = "INVALIDATED"
	case Delete:
		if out.Status == "DELETED" && version == out.Version {
			return out, nil
		}
		if out.Status == "DELETED" || version != args.Version {
			return result{}, store.ErrVersionConflict
		}
		if err := store.PreserveMemoryTombstone(ctx, tx, scope, args.ID, content); err != nil {
			return result{}, err
		}
		out.Status, content = "DELETED", ""
	}
	_, err = tx.ExecContext(ctx, `UPDATE harness_memory_item SET status=?,version=?,content=?,superseded_by=?
	WHERE user_id=? AND workspace_id=? AND memory_id=?`, out.Status, out.Version, content, next, scope.UserID, scope.WorkspaceID, args.ID)
	return out, err
}

func (m Manager) Register(tools map[string]agent.Tool) {
	for _, name := range []string{Remember, Supersede, Invalidate, Delete} {
		tools[name] = func(ctx context.Context, run agent.Run, req agent.CapabilityRequest) (any, error) {
			value, err := m.Apply(ctx, store.MemoryScope{UserID: run.UserID, WorkspaceID: run.WorkspaceID}, name, req.Args)
			switch {
			case errors.Is(err, ErrInvalid):
				err = agent.CapabilityError{Code: "INVALID_MEMORY_ARGUMENTS", Message: err.Error()}
			case errors.Is(err, ErrTombstone), errors.Is(err, store.ErrVersionConflict):
				err = agent.CapabilityError{Code: "MEMORY_CONFLICT", Message: err.Error()}
			}
			return value, err
		}
	}
}

func Tools() []provider.Tool {
	descriptions := []struct {
		name, text   string
		target, body bool
	}{
		{Remember, "Save an explicitly requested durable preference or fact in this workspace", false, true},
		{Supersede, "Replace an active memory with new content using its visible ID and version", true, true},
		{Invalidate, "Stop using an active memory using its visible ID and version", true, false},
		{Delete, "Erase a memory body using its visible ID and version", true, false},
	}
	var tools []provider.Tool
	for _, desc := range descriptions {
		properties := make(map[string]any)
		var required []string
		if desc.target {
			properties["memory_id"] = map[string]string{"type": "string"}
			properties["version"] = map[string]string{"type": "integer"}
			required = append(required, "memory_id", "version")
		}
		if desc.body {
			properties["content"] = map[string]string{"type": "string"}
			required = append(required, "content")
		}
		slices.Sort(required)
		raw, _ := json.Marshal(map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false})
		tools = append(tools, provider.Tool{Name: desc.name, Description: desc.text, Parameters: raw})
	}
	return tools
}

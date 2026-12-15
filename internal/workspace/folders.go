package workspace

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type workspaceInfo struct {
	ID          int64   `json:"workspaceId"`
	Code        string  `json:"workspaceCode"`
	Name        string  `json:"workspaceName"`
	Default     bool    `json:"isDefault"`
	Status      string  `json:"status"`
	Owner       int64   `json:"ownerUserId"`
	Description *string `json:"description"`
}

type folderInfo struct {
	ID        int64      `json:"folderId"`
	Code      string     `json:"folderCode"`
	Workspace int64      `json:"workspaceId"`
	Parent    *int64     `json:"parentId"`
	Name      string     `json:"name"`
	Root      bool       `json:"root"`
	Status    string     `json:"status"`
	DeletedAt *localTime `json:"deletedAt"`
}

type folderCommand struct {
	ParentID       int64  `json:"parentId"`
	TargetParentID int64  `json:"targetParentId"`
	Name           string `json:"name"`
}

const folderColumns = "id,folder_code,workspace_id,parent_id,name,is_root,status,deleted_at"

func (s *Server) assertOwner(ctx context.Context, id, user int64) error {
	var owner int64
	var status int
	err := s.db.QueryRowContext(ctx, "SELECT owner_user_id,status FROM workspace WHERE id=?", id).Scan(&owner, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return apiError{"W404", "Workspace不存在"}
	}
	if err != nil {
		return err
	}
	if status != 0 {
		return apiError{"W403", "Workspace当前不可用"}
	}
	if owner != user {
		return apiError{"W403", "仅 Workspace 所有者可执行此操作"}
	}
	return nil
}

func (s *Server) myWorkspaces(_ http.ResponseWriter, r *http.Request, userID, _ int64) (any, error) {
	ctx := r.Context()
	u, err := s.users.ByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if u.Status != "ACTIVE" {
		return nil, userUnavailable
	}
	var id int64
	err = s.db.QueryRowContext(ctx, "SELECT id FROM workspace WHERE owner_user_id=?", userID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.createPersonalWorkspace(ctx, u)
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id,workspace_code,workspace_name,is_default,status,owner_user_id,description FROM workspace WHERE owner_user_id=? AND status=0 ORDER BY created_at,id", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	workspaces := make([]workspaceInfo, 0)
	for rows.Next() {
		var ws workspaceInfo
		var status int
		if err := rows.Scan(&ws.ID, &ws.Code, &ws.Name, &ws.Default, &status, &ws.Owner, &ws.Description); err != nil {
			return nil, err
		}
		ws.Status = label([]string{"ACTIVE", "ARCHIVED", "DELETED"}, status)
		workspaces = append(workspaces, ws)
	}
	return map[string]any{"workspaces": workspaces}, rows.Err()
}

func (s *Server) createPersonalWorkspace(ctx context.Context, u user) error {
	unlock, err := s.locks.Acquire(ctx, "workspace:personal:create:"+strconv.FormatInt(u.ID, 10))
	if err != nil {
		return err
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return transaction(ctx, s.db, func(tx *sql.Tx) error {
		var id int64
		err := tx.QueryRowContext(ctx, "SELECT id FROM workspace WHERE owner_user_id=?", u.ID).Scan(&id)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		result, err := tx.ExecContext(ctx, "INSERT INTO workspace (workspace_code,workspace_name,is_default,status,owner_user_id) VALUES (?,?,1,0,?)",
			resourceCode("ws_"), u.Username+" 的个人资料库", u.ID)
		if duplicate(err) {
			return tx.QueryRowContext(ctx, "SELECT id FROM workspace WHERE owner_user_id=?", u.ID).Scan(&id)
		}
		if err != nil {
			return err
		}
		id, err = result.LastInsertId()
		if err != nil {
			return err
		}
		_, err = ensureRoot(ctx, tx, id)
		return err
	})
}

func scanFolder(row scanner) (folderInfo, error) {
	var f folderInfo
	var status int
	var deleted sql.NullTime
	err := row.Scan(&f.ID, &f.Code, &f.Workspace, &f.Parent, &f.Name, &f.Root, &status, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return f, folderMissing
	}
	f.Status = label([]string{"ACTIVE", "DELETED"}, status)
	f.DeletedAt = sqlTime(deleted)
	return f, err
}

func lookupFolder(ctx context.Context, q queries, workspaceID, folderID int64) (folderInfo, error) {
	return scanFolder(q.QueryRowContext(ctx, "SELECT "+folderColumns+" FROM folder WHERE workspace_id=? AND id=?", workspaceID, folderID))
}

func ensureRoot(ctx context.Context, q queries, workspaceID int64) (folderInfo, error) {
	query := "SELECT " + folderColumns + " FROM folder WHERE root_workspace_id=?"
	f, err := scanFolder(q.QueryRowContext(ctx, query, workspaceID))
	if !errors.Is(err, folderMissing) {
		return f, err
	}
	_, err = q.ExecContext(ctx, "INSERT INTO folder (folder_code,workspace_id,name,is_root,status) VALUES (?,?,'根目录',1,0)", resourceCode("fld_"), workspaceID)
	if err != nil {
		return f, err
	}
	return scanFolder(q.QueryRowContext(ctx, query, workspaceID))
}

func (s *Server) rootFolder(_ http.ResponseWriter, r *http.Request, _, workspaceID int64) (any, error) {
	ctx := r.Context()
	var root folderInfo
	err := s.treeTransaction(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		root, err = ensureRoot(ctx, tx, workspaceID)
		if err == nil && (root.Status != "ACTIVE" || root.Parent != nil || root.DeletedAt != nil) {
			return errors.New("invalid workspace root")
		}
		return err
	})
	return root, err
}

func accessibleFolder(ctx context.Context, q queries, workspaceID, folderID, forbiddenAncestor int64) (folderInfo, error) {
	return walkFolder(folderID, forbiddenAncestor, func(id int64) (folderInfo, error) {
		return lookupFolder(ctx, q, workspaceID, id)
	})
}

func walkFolder(folderID, forbiddenAncestor int64, lookup func(int64) (folderInfo, error)) (folderInfo, error) {
	var first folderInfo
	visited := make(map[int64]bool)
	for id := folderID; ; {
		if id == forbiddenAncestor && forbiddenAncestor != 0 {
			return first, apiError{"R400", "文件夹不能移动到自身或子目录"}
		}
		if id <= 0 || visited[id] {
			return first, folderMissing
		}
		visited[id] = true
		f, err := lookup(id)
		if err != nil {
			return first, err
		}
		if f.Status != "ACTIVE" || f.DeletedAt != nil {
			return first, folderMissing
		}
		if id == folderID {
			first = f
		}
		if f.Root && f.Parent == nil {
			return first, nil
		}
		if f.Root || f.Parent == nil {
			return first, folderMissing
		}
		id = *f.Parent
	}
}

func (s *Server) folderChildren(_ http.ResponseWriter, r *http.Request, _, workspaceID int64) (any, error) {
	ctx := r.Context()
	id, err := positiveID(r.PathValue("folderId"))
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	f, err := accessibleFolder(ctx, tx, workspaceID, id, 0)
	if err != nil {
		return nil, err
	}
	folders, err := childFolders(ctx, tx, workspaceID, id)
	if err != nil {
		return nil, err
	}
	docs, err := queryDocuments(ctx, tx, "d.workspace_id=? AND d.parent_id=? AND d.status IN (2,4) ORDER BY d.file_name,d.id", workspaceID, id)
	if err != nil {
		return nil, err
	}
	for i := range docs {
		docs[i].ID, docs[i].VersionID, docs[i].CreatedAt, docs[i].UpdatedAt = nil, nil, nil, nil
		docs[i].Source = nil
	}
	return map[string]any{"currentFolder": f, "folders": folders, "documents": docs}, tx.Commit()
}

func childFolders(ctx context.Context, q queries, workspaceID, id int64) ([]folderInfo, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+folderColumns+" FROM folder WHERE workspace_id=? AND parent_id=? AND status=0 ORDER BY name,id", workspaceID, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	folders := make([]folderInfo, 0)
	for rows.Next() {
		folder, err := scanFolder(rows)
		if err != nil {
			return nil, err
		}
		folders = append(folders, folder)
	}
	return folders, rows.Err()
}

func (s *Server) changeFolder(action string) endpoint {
	return func(w http.ResponseWriter, r *http.Request, _, workspaceID int64) (any, error) {
		var data folderCommand
		var id int64
		var err error
		if action != "create" {
			id, err = positiveID(r.PathValue("folderId"))
			if err != nil {
				return nil, err
			}
		}
		if action != "delete" && action != "restore" {
			data, err = readData[folderCommand](w, r, 1<<20)
			if err != nil {
				return nil, err
			}
		}
		ctx := r.Context()
		var f folderInfo
		err = s.treeTransaction(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
			f, err = mutateFolder(ctx, tx, workspaceID, id, action, data)
			return err
		})
		if action == "delete" {
			return true, err
		}
		return f, err
	}
}

func mutateFolder(ctx context.Context, tx *sql.Tx, workspaceID, id int64, action string, data folderCommand) (folderInfo, error) {
	var f folderInfo
	var err error
	if action != "create" {
		f, err = lookupFolder(ctx, tx, workspaceID, id)
		if err != nil {
			return f, err
		}
		if f.Root {
			return f, rootImmutable
		}
		if action == "delete" && f.Status == "DELETED" {
			return f, nil
		}
		if action == "restore" {
			if f.Status != "DELETED" || f.Parent == nil {
				return f, folderMissing
			}
		} else if _, err := accessibleFolder(ctx, tx, workspaceID, id, 0); err != nil {
			return f, err
		}
	}

	switch action {
	case "delete":
		_, err = tx.ExecContext(ctx, "UPDATE folder SET status=1,deleted_at=NOW() WHERE id=?", id)
		return f, err
	case "create", "rename":
		f.Name = strings.TrimSpace(data.Name)
		if f.Name == "" {
			return f, apiError{"R400", "文件夹名称不能为空"}
		}
		if f.Name == "." || f.Name == ".." || utf8.RuneCountInString(f.Name) > 255 {
			return f, invalid
		}
	case "move":
		f.Parent = &data.TargetParentID
	}
	if action == "create" {
		f.Parent = &data.ParentID
	}
	if f.Parent == nil {
		return f, folderMissing
	}
	if _, err := accessibleFolder(ctx, tx, workspaceID, *f.Parent, id); err != nil {
		return f, err
	}
	var taken bool
	err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM folder WHERE workspace_id=? AND parent_id=? AND name=? AND status=0 AND id<>?)",
		workspaceID, *f.Parent, f.Name, id).Scan(&taken)
	if err != nil {
		return f, err
	}
	if taken {
		return f, apiError{"R409", "同级目录已存在同名文件夹"}
	}

	if action == "create" {
		result, err := tx.ExecContext(ctx, "INSERT INTO folder (folder_code,workspace_id,parent_id,name) VALUES (?,?,?,?)", resourceCode("fld_"), workspaceID, *f.Parent, f.Name)
		if err != nil {
			return f, err
		}
		id, err = result.LastInsertId()
		if err != nil {
			return f, err
		}
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE folder SET parent_id=?,name=?,status=0,deleted_at=NULL WHERE id=?", *f.Parent, f.Name, id)
		if err != nil {
			return f, err
		}
	}
	return lookupFolder(ctx, tx, workspaceID, id)
}

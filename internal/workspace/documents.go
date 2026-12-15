package workspace

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

const markdownType = "text/markdown; charset=utf-8"

var (
	docEmpty        = apiError{"D400", "文档内容不能为空"}
	versionMissing  = apiError{"D404", "文档版本不存在"}
	versionConflict = apiError{"D409", "文档版本已发生变化"}
	updatePending   = apiError{"D202", "文档更新仍在处理中"}
)

// IndexHook registers durable index work using the transaction that changed the
// document. A hook error rolls back both the document change and index work.
type IndexHook interface {
	Register(context.Context, *sql.Tx, DocumentIndexInput) error
}

type DocumentIndexInput struct {
	WorkspaceID int64
	DocumentID  int64
	VersionID   int64
	Revision    int64
}

type documentInfo struct {
	ID        *int64     `json:"documentId"`
	Code      string     `json:"documentCode"`
	Workspace int64      `json:"workspaceId"`
	Parent    int64      `json:"parentId"`
	Owner     int64      `json:"ownerUserId"`
	Title     string     `json:"title"`
	Name      string     `json:"fileName"`
	Source    *string    `json:"source"`
	Content   *string    `json:"content"`
	Type      string     `json:"documentType"`
	Status    string     `json:"status"`
	VersionNo *int64     `json:"currentVersionNo"`
	VersionID *int64     `json:"currentVersionId"`
	DeletedAt *localTime `json:"deletedAt"`
	CreatedAt *localTime `json:"createdAt"`
	UpdatedAt *localTime `json:"updatedAt"`
	revision  int64
	bucket    string
	path      string
}

type documentCommand struct {
	ParentID          int64  `json:"parentId"`
	TargetParentID    int64  `json:"targetParentId"`
	Name              string `json:"fileName"`
	Content           string `json:"content"`
	ExpectedVersionID int64  `json:"expectedVersionId"`
}

const documentSelect = `SELECT d.id,d.document_code,d.workspace_id,d.parent_id,d.owner_user_id,d.title,d.file_name,
 d.document_type,d.status,d.current_version_no,d.index_input_revision,d.deleted_at,d.created_at,d.updated_at,
 v.id,v.bucket_name,v.storage_path
 FROM document d LEFT JOIN document_version v ON v.document_id=d.id AND v.version_no=d.current_version_no WHERE `

func scanDocument(row scanner) (documentInfo, error) {
	var doc documentInfo
	var typ, status int
	var deleted, created, updated sql.NullTime
	var bucket, path sql.NullString
	err := row.Scan(&doc.ID, &doc.Code, &doc.Workspace, &doc.Parent, &doc.Owner, &doc.Title, &doc.Name,
		&typ, &status, &doc.VersionNo, &doc.revision, &deleted, &created, &updated, &doc.VersionID, &bucket, &path)
	if errors.Is(err, sql.ErrNoRows) {
		return doc, docMissing
	}
	if err != nil {
		return doc, err
	}
	doc.Type = label([]string{"LOCAL_UPLOADED", "PLATFORM_CREATED"}, typ)
	doc.Source = &doc.Type
	doc.Status = label([]string{"CREATING", "WRITING", "ACTIVE", "DELETED", "FAILED"}, status)
	doc.DeletedAt, doc.CreatedAt, doc.UpdatedAt = sqlTime(deleted), sqlTime(created), sqlTime(updated)
	doc.bucket, doc.path = bucket.String, path.String
	return doc, nil
}

func queryDocuments(ctx context.Context, q queries, filter string, args ...any) ([]documentInfo, error) {
	rows, err := q.QueryContext(ctx, documentSelect+filter, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]documentInfo, 0)
	for rows.Next() {
		doc, err := scanDocument(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, doc)
	}
	return result, rows.Err()
}

func lookupDocument(ctx context.Context, q queries, workspaceID int64, code string) (documentInfo, error) {
	return scanDocument(q.QueryRowContext(ctx, documentSelect+"d.workspace_id=? AND d.document_code=?", workspaceID, code))
}

func lockDocument(ctx context.Context, tx *sql.Tx, workspaceID int64, code string) error {
	var id int64
	err := tx.QueryRowContext(ctx, "SELECT id FROM document WHERE workspace_id=? AND document_code=? FOR UPDATE", workspaceID, code).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return docMissing
	}
	return err
}

func activeDocument(ctx context.Context, q queries, workspaceID int64, code string) (documentInfo, error) {
	doc, err := lookupDocument(ctx, q, workspaceID, code)
	if err != nil {
		return doc, err
	}
	if doc.Status != "ACTIVE" || doc.VersionID == nil {
		return doc, docUnavailable
	}
	_, err = accessibleFolder(ctx, q, workspaceID, doc.Parent, 0)
	return doc, err
}

func (s *Server) listDocuments(_ http.ResponseWriter, r *http.Request, _, workspaceID int64) (any, error) {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	docs, err := queryDocuments(ctx, tx, "d.workspace_id=? AND d.status IN (2,4) ORDER BY d.updated_at DESC,d.id DESC", workspaceID)
	if err != nil {
		return nil, err
	}
	visible := docs[:0]
	parents := make(map[int64]error)
	for _, doc := range docs {
		err, checked := parents[doc.Parent]
		if !checked {
			_, err = accessibleFolder(ctx, tx, workspaceID, doc.Parent, 0)
			parents[doc.Parent] = err
		}
		if errors.Is(err, folderMissing) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if doc.VersionNo != nil && doc.VersionID == nil {
			return nil, docUnavailable
		}
		visible = append(visible, doc)
	}
	return map[string]any{"documents": visible}, tx.Commit()
}

func (s *Server) documentDetail(_ http.ResponseWriter, r *http.Request, _, workspaceID int64) (any, error) {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	doc, err := activeDocument(ctx, tx, workspaceID, r.PathValue("documentCode"))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if !isMarkdown(doc.Name) {
		return doc, nil
	}
	object, err := s.objects.Open(ctx, doc.bucket, doc.path)
	if err != nil {
		return nil, documentReadError(err)
	}
	defer object.Close()
	content, err := io.ReadAll(io.LimitReader(object, s.cfg.MaxUploadBytes+1))
	if err != nil {
		return nil, documentReadError(err)
	}
	if int64(len(content)) > s.cfg.MaxUploadBytes {
		return nil, storageError
	}
	value := strings.ToValidUTF8(string(content), "\uFFFD")
	doc.Content = &value
	return doc, nil
}

func isMarkdown(name string) bool { return strings.HasSuffix(strings.ToLower(name), ".md") }

func documentFileName(raw string, markdown bool) (string, error) {
	name := strings.NewReplacer("\\", "_", "/", "_").Replace(strings.TrimSpace(raw))
	if name == "" {
		return "", apiError{"D400", "文档标题不能为空"}
	}
	if markdown && !isMarkdown(name) {
		name += ".md"
	}
	if utf8.RuneCountInString(name) > 255 {
		return "", invalid
	}
	return name, nil
}

func documentTitle(name string) string {
	if dot := strings.LastIndexByte(name, '.'); dot > 0 {
		return name[:dot]
	}
	return name
}

func requireAvailableName(ctx context.Context, q queries, workspaceID, parentID, selfID int64, name string) error {
	var taken bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM document
  WHERE workspace_id=? AND parent_id=? AND file_name=? AND status<>3 AND id<>?)`,
		workspaceID, parentID, name, selfID).Scan(&taken)
	if err != nil {
		return err
	}
	if taken {
		return docNameTaken
	}
	return nil
}

func (s *Server) changeDocument(action string) endpoint {
	return func(w http.ResponseWriter, r *http.Request, _, workspaceID int64) (any, error) {
		var data documentCommand
		if action == "rename" || action == "move" {
			var err error
			data, err = readData[documentCommand](w, r, 1<<20)
			if err != nil {
				return nil, err
			}
		}
		ctx, code := r.Context(), r.PathValue("documentCode")
		var doc documentInfo
		err := s.treeTransaction(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
			if err := lockDocument(ctx, tx, workspaceID, code); err != nil {
				return err
			}
			var err error
			doc, err = lookupDocument(ctx, tx, workspaceID, code)
			if err != nil {
				return err
			}
			if (action == "delete" && doc.Status == "DELETED") || (action == "restore" && doc.Status == "ACTIVE") {
				return nil
			}
			if (action == "restore" && doc.Status != "DELETED") || (action != "restore" && doc.Status != "ACTIVE") || doc.VersionID == nil {
				return docUnavailable
			}
			if _, err := accessibleFolder(ctx, tx, workspaceID, doc.Parent, 0); err != nil {
				return err
			}
			switch action {
			case "delete":
				_, err = tx.ExecContext(ctx, "UPDATE document SET status=3,deleted_at=NOW() WHERE id=?", *doc.ID)
			case "restore":
				_, err = tx.ExecContext(ctx, "UPDATE document SET status=2,deleted_at=NULL WHERE id=?", *doc.ID)
			case "move":
				if _, err := accessibleFolder(ctx, tx, workspaceID, data.TargetParentID, 0); err != nil {
					return err
				}
				if err := requireAvailableName(ctx, tx, workspaceID, data.TargetParentID, *doc.ID, doc.Name); err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, "UPDATE document SET parent_id=? WHERE id=?", data.TargetParentID, *doc.ID)
			case "rename":
				name, err := documentFileName(data.Name, doc.Type == "PLATFORM_CREATED")
				if err != nil || name == doc.Name {
					return err
				}
				if err := requireAvailableName(ctx, tx, workspaceID, doc.Parent, *doc.ID, name); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "UPDATE document SET title=?,file_name=?,index_input_revision=index_input_revision+1 WHERE id=?",
					documentTitle(name), name, *doc.ID); err != nil {
					return err
				}
				err = s.registerIndex(ctx, tx, workspaceID, *doc.ID, *doc.VersionID, doc.revision+1)
				if err != nil {
					return err
				}
			}
			if err != nil {
				return err
			}
			doc, err = lookupDocument(ctx, tx, workspaceID, code)
			return err
		})
		return doc, err
	}
}

func (s *Server) registerIndex(ctx context.Context, tx *sql.Tx, workspaceID, documentID, versionID, revision int64) error {
	if s.IndexHook == nil {
		return nil
	}
	return s.IndexHook.Register(ctx, tx, DocumentIndexInput{workspaceID, documentID, versionID, revision})
}

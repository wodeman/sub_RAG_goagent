package workspace

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/minio/minio-go/v7"
)

type uploadRequest struct {
	parent, owner, workspace int64
	name, contentType, key   string
	size                     int64
	platform                 bool
}

type uploadTask struct {
	code                              string
	document, version, creator        int64
	bucket, target, contentType, hash string
	staging                           sql.NullString
	size                              int64
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request, userID, workspaceID int64) (any, error) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || utf8.RuneCountInString(key) > 128 {
		return nil, invalid
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadBytes+(1<<20))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		return nil, invalid
	}
	defer r.MultipartForm.RemoveAll()
	file, header, err := r.FormFile("file")
	if err != nil {
		return nil, docEmpty
	}
	defer file.Close()
	if header.Size == 0 || strings.TrimSpace(header.Filename) == "" {
		return nil, docEmpty
	}
	if header.Size > s.cfg.MaxUploadBytes {
		return nil, invalid
	}
	parent, err := positiveID(r.FormValue("parentId"))
	if err != nil {
		return nil, folderMissing
	}
	name, err := documentFileName(header.Filename, false)
	if err != nil {
		return nil, err
	}
	contentType := header.Header.Get("Content-Type")
	if strings.TrimSpace(contentType) == "" {
		contentType = "application/octet-stream"
	}
	if len(contentType) > 128 {
		return nil, invalid
	}
	doc, err := s.scheduleDocument(r.Context(), uploadRequest{
		parent: parent, owner: userID, workspace: workspaceID, name: name, key: key,
		contentType: contentType, size: header.Size,
	}, file)
	return map[string]string{"documentCode": doc.Code}, err
}

func (s *Server) createMarkdown(w http.ResponseWriter, r *http.Request, userID, workspaceID int64) (any, error) {
	data, err := readData[documentCommand](w, r, 6*s.cfg.MaxUploadBytes+(1<<20))
	if err != nil {
		return nil, err
	}
	if int64(len(data.Content)) > s.cfg.MaxUploadBytes {
		return nil, invalid
	}
	name, err := documentFileName(data.Name, true)
	if err != nil {
		return nil, err
	}
	return s.scheduleDocument(r.Context(), uploadRequest{
		parent: data.ParentID, owner: userID, workspace: workspaceID, name: name,
		contentType: markdownType, size: int64(len(data.Content)), platform: true,
	}, strings.NewReader(data.Content))
}

func (s *Server) scheduleDocument(ctx context.Context, request uploadRequest, body io.Reader) (documentInfo, error) {
	var doc documentInfo
	docCode := resourceCode("doc_")
	task, err := s.stageDocument(ctx, docCode, request.contentType, body, request.size)
	if err != nil {
		return doc, err
	}
	task.creator = request.owner
	task.version = 1
	task.target = versionPath(request.workspace, docCode, 1)
	retained := false
	defer func() {
		if !retained {
			s.removeObject(task.bucket, task.staging.String)
		}
	}()
	err = s.treeTransaction(ctx, request.workspace, func(ctx context.Context, tx *sql.Tx) error {
		if request.key != "" {
			existing, err := reuseUpload(ctx, tx, request, task.hash)
			if !errors.Is(err, sql.ErrNoRows) {
				doc = existing
				return err
			}
		}
		err := insertDocumentUpload(ctx, tx, request, docCode, &task)
		if duplicate(err) && request.key != "" {
			doc, err = reuseUpload(ctx, tx, request, task.hash)
			return err
		}
		if err != nil {
			return err
		}
		doc, err = lookupDocument(ctx, tx, request.workspace, docCode)
		// A commit error can leave the outcome unknown. Keep the staged object in that case.
		retained = err == nil
		return err
	})
	return doc, err
}

func insertDocumentUpload(ctx context.Context, tx *sql.Tx, request uploadRequest, docCode string, task *uploadTask) error {
	if _, err := accessibleFolder(ctx, tx, request.workspace, request.parent, 0); err != nil {
		return err
	}
	if err := requireAvailableName(ctx, tx, request.workspace, request.parent, 0, request.name); err != nil {
		return err
	}
	var key *string
	if request.key != "" {
		key = &request.key
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO document
   (document_code,workspace_id,parent_id,owner_user_id,title,file_name,document_type,idempotency_key)
   VALUES (?,?,?,?,?,?,?,?)`, docCode, request.workspace, request.parent, request.owner,
		documentTitle(request.name), request.name, request.platform, key)
	if err != nil {
		return err
	}
	task.document, err = result.LastInsertId()
	if err != nil {
		return err
	}
	return insertUpload(ctx, tx, *task, "")
}

func reuseUpload(ctx context.Context, q queries, request uploadRequest, hash string) (documentInfo, error) {
	var id, parent int64
	var doc documentInfo
	var name string
	var contentType, contentHash sql.NullString
	err := q.QueryRowContext(ctx, `SELECT d.id,d.document_code,d.parent_id,d.file_name,
  COALESCE(v.content_type,t.content_type),COALESCE(v.content_hash,t.content_hash)
  FROM document d LEFT JOIN document_version v ON d.id=v.document_id AND v.version_no=1
  LEFT JOIN document_upload_task t ON d.id=t.document_id AND t.version_no=1
  WHERE d.workspace_id=? AND d.owner_user_id=? AND d.idempotency_key=?`,
		request.workspace, request.owner, request.key).Scan(&id, &doc.Code, &parent, &name, &contentType, &contentHash)
	if err != nil {
		return doc, err
	}
	if parent != request.parent || name != request.name || contentType.String != request.contentType || contentHash.String != hash {
		return doc, invalid
	}
	return doc, nil
}

func (s *Server) editMarkdown(w http.ResponseWriter, r *http.Request, userID, workspaceID int64) (any, error) {
	data, err := readData[documentCommand](w, r, 6*s.cfg.MaxUploadBytes+(1<<20))
	if err != nil {
		return nil, err
	}
	if data.ExpectedVersionID <= 0 || int64(len(data.Content)) > s.cfg.MaxUploadBytes {
		return nil, invalid
	}
	ctx, docCode := r.Context(), r.PathValue("documentCode")
	current, err := activeDocument(ctx, s.db, workspaceID, docCode)
	if err != nil {
		return nil, err
	}
	if err := checkVersion(ctx, s.db, current, data.ExpectedVersionID); err != nil {
		return nil, err
	}
	task, err := s.stageDocument(ctx, docCode, markdownType, strings.NewReader(data.Content), int64(len(data.Content)))
	if err != nil {
		return nil, err
	}
	task.document, task.creator, task.version = *current.ID, userID, *current.VersionNo+1
	task.target = versionPath(workspaceID, docCode, task.version)
	retained := false
	defer func() {
		if !retained {
			s.removeObject(task.bucket, task.staging.String)
		}
	}()
	token := code("")
	err = s.treeTransaction(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		if err := lockDocument(ctx, tx, workspaceID, docCode); err != nil {
			return err
		}
		doc, err := activeDocument(ctx, tx, workspaceID, docCode)
		if err != nil {
			return err
		}
		if err := checkVersion(ctx, tx, doc, data.ExpectedVersionID); err != nil {
			return err
		}
		if err := insertEditUpload(ctx, tx, task, token); err != nil {
			return err
		}
		retained = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	complete, err := s.executeUpload(ctx, task.code, token)
	if err != nil {
		return nil, err
	}
	if !complete {
		return nil, updatePending
	}
	return s.documentDetail(w, r, userID, workspaceID)
}

func insertEditUpload(ctx context.Context, tx *sql.Tx, task uploadTask, token string) error {
	result, err := tx.ExecContext(ctx, "UPDATE document SET status=1 WHERE id=? AND status=2 AND current_version_no=?",
		task.document, task.version-1)
	if err := requireChanged(result, err, versionConflict); err != nil {
		return err
	}
	return insertUpload(ctx, tx, task, token)
}

func checkVersion(ctx context.Context, q queries, doc documentInfo, expected int64) error {
	if doc.VersionID == nil {
		return docUnavailable
	}
	if *doc.VersionID == expected {
		return nil
	}
	var exists bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM document_version WHERE id=? AND document_id=?)", expected, *doc.ID).Scan(&exists)
	if err != nil {
		return err
	}
	if !exists {
		return versionMissing
	}
	return versionConflict
}

func versionPath(workspace int64, docCode string, version int64) string {
	return fmt.Sprintf("workspace/%d/documents/%s/versions/%d", workspace, docCode, version)
}

func (s *Server) stageDocument(ctx context.Context, docCode, contentType string, body io.Reader, size int64) (uploadTask, error) {
	hash := sha256.New()
	task := uploadTask{code: code("upload_"), bucket: s.cfg.MinIOBucket, size: size, contentType: contentType}
	task.staging = sql.NullString{String: "staging/documents/" + docCode + "/" + code(""), Valid: true}
	if err := s.objects.Put(ctx, task.bucket, task.staging.String, contentType, io.TeeReader(body, hash), size); err != nil {
		slog.Warn("stage document", "error", err)
		s.removeObject(task.bucket, task.staging.String)
		return task, storageError
	}
	task.hash = hex.EncodeToString(hash.Sum(nil))
	return task, nil
}

func (s *Server) removeObject(bucket, path string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.objects.Remove(ctx, bucket, path); err != nil {
		slog.Warn("remove staged object", "error", err, "path", path)
	}
}

func documentReadError(err error) error {
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return apiError{"D404", "文档内容不存在"}
	}
	slog.Warn("read document object", "error", err)
	return storageError
}

func insertUpload(ctx context.Context, tx *sql.Tx, t uploadTask, token string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO document_upload_task
  (task_code,document_id,version_no,created_by,staging_path,target_path,content_type,bucket_name,content_size,content_hash,
  status,execution_token,running_lease_until) VALUES (?,?,?,?,?,?,?,?,?,?,IF(?='',0,1),NULLIF(?,''),IF(?='',NULL,DATE_ADD(NOW(),INTERVAL 10 MINUTE)))`,
		t.code, t.document, t.version, t.creator, t.staging, t.target, t.contentType, t.bucket, t.size, t.hash, token, token, token)
	if err != nil {
		return err
	}
	return enqueueUpload(ctx, tx, t.code)
}

func enqueueUpload(ctx context.Context, q queries, taskCode string) error {
	_, err := q.ExecContext(ctx, "INSERT INTO document_upload_outbox_event (event_code,task_code,status) VALUES (?,?,0)",
		code("outbox_"), taskCode)
	return err
}

func requireChanged(result sql.Result, err, conflict error) error {
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return conflict
	}
	return nil
}

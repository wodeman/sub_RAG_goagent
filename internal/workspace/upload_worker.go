package workspace

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

const maxUploadRetries = 3

// executeUpload holds the task row until copy and commit are finished. Other
// deliveries can safely acknowledge a task another worker already completed.
func (s *Server) executeUpload(ctx context.Context, taskCode, executionToken string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var completed bool
	var copiedTask uploadTask
	err := transaction(ctx, s.db, func(tx *sql.Tx) error {
		var t uploadTask
		var status, retries int
		var owner sql.NullString
		t.code = taskCode
		err := tx.QueryRowContext(ctx, `SELECT document_id,version_no,created_by,bucket_name,target_path,content_type,
   content_hash,staging_path,content_size,status,retry_count,execution_token
   FROM document_upload_task WHERE task_code=? FOR UPDATE`, taskCode).
			Scan(&t.document, &t.version, &t.creator, &t.bucket, &t.target, &t.contentType, &t.hash,
				&t.staging, &t.size, &status, &retries, &owner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		completed = status == 2
		if executionToken == "" && status != 0 {
			return nil
		}
		if executionToken != "" && (status != 1 || owner.String != executionToken) {
			return nil
		}

		var copyErr error
		if t.staging.Valid {
			copyCtx, stopCopy := context.WithTimeout(ctx, 30*time.Second)
			copyErr = s.objects.Copy(copyCtx, t.bucket, t.staging.String, t.target, t.contentType)
			stopCopy()
		} else {
			copyErr = errors.New("missing staged object path")
		}
		if copyErr != nil {
			slog.Warn("copy document upload", "task", taskCode, "error", copyErr)
			return failUpload(ctx, tx, t.document, taskCode, retries, "复制文档对象失败")
		}
		if err := s.completeUpload(ctx, tx, t); err != nil {
			return err
		}
		completed = true
		copiedTask = t
		return nil
	})
	if err == nil && copiedTask.staging.Valid {
		s.removeObject(copiedTask.bucket, copiedTask.staging.String)
	}
	return completed && err == nil, err
}

func (s *Server) completeUpload(ctx context.Context, tx *sql.Tx, t uploadTask) error {
	var workspaceID, revision int64
	var current sql.NullInt64
	var status int
	err := tx.QueryRowContext(ctx, "SELECT workspace_id,index_input_revision,current_version_no,status FROM document WHERE id=? FOR UPDATE",
		t.document).Scan(&workspaceID, &revision, &current, &status)
	if err != nil {
		return err
	}
	if (t.version == 1 && (current.Valid || status != 0)) ||
		(t.version > 1 && (!current.Valid || current.Int64 != t.version-1 || status != 1)) {
		return fmt.Errorf("upload %s cannot activate document %d version %d from state %d", t.code, t.document, t.version, status)
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO document_version
  (document_id,version_no,storage_type,bucket_name,storage_path,content_type,content_size,content_hash,created_by)
  VALUES (?,?,0,?,?,?,?,?,?)`, t.document, t.version, t.bucket, t.target, t.contentType, t.size, t.hash, t.creator)
	if err != nil {
		return err
	}
	versionID, err := result.LastInsertId()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE document SET status=2,current_version_no=?,index_input_revision=index_input_revision+1
  WHERE id=?`, t.version, t.document); err != nil {
		return err
	}
	if err := s.registerIndex(ctx, tx, workspaceID, t.document, versionID, revision+1); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE document_upload_task SET status=2,execution_token=NULL,running_lease_until=NULL,
  next_retry_at=NULL,failure_reason=NULL WHERE task_code=?`, t.code)
	return err
}

func failUpload(ctx context.Context, tx *sql.Tx, docID int64, taskCode string, retries int, reason string) error {
	if retries < maxUploadRetries {
		_, err := tx.ExecContext(ctx, `UPDATE document_upload_task SET status=3,retry_count=retry_count+1,
   next_retry_at=DATE_ADD(NOW(),INTERVAL 1 MINUTE),execution_token=NULL,running_lease_until=NULL,failure_reason=?
   WHERE task_code=?`, reason, taskCode)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE document_upload_task SET status=4,next_retry_at=NULL,
  execution_token=NULL,running_lease_until=NULL,failure_reason=? WHERE task_code=?`, reason, taskCode)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE document SET status=4 WHERE id=? AND status IN (0,1)", docID)
	return err
}

func (s *Server) recoverUploads(ctx context.Context) error {
	for range 100 {
		var found bool
		err := transaction(ctx, s.db, func(tx *sql.Tx) error {
			var taskCode string
			var docID int64
			var status, retries int
			err := tx.QueryRowContext(ctx, `SELECT task_code,document_id,status,retry_count FROM document_upload_task
    WHERE (status=3 AND next_retry_at<=NOW()) OR (status=1 AND running_lease_until<=NOW())
    ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&taskCode, &docID, &status, &retries)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			found = true
			if status == 1 {
				return failUpload(ctx, tx, docID, taskCode, retries, "上传任务执行租约已过期")
			}
			_, err = tx.ExecContext(ctx, `UPDATE document_upload_task SET status=0,next_retry_at=NULL WHERE task_code=?`, taskCode)
			if err != nil {
				return err
			}
			return enqueueUpload(ctx, tx, taskCode)
		})
		if err != nil || !found {
			return err
		}
	}
	return nil
}

func (s *Server) cleanupUploads(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT task_code,bucket_name,staging_path FROM document_upload_task
  WHERE status IN (2,4) AND staging_path IS NOT NULL ORDER BY updated_at LIMIT 100`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type stagedObject struct{ task, bucket, path string }
	var objects []stagedObject
	for rows.Next() {
		var object stagedObject
		if err := rows.Scan(&object.task, &object.bucket, &object.path); err != nil {
			return err
		}
		objects = append(objects, object)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, object := range objects {
		if err := s.objects.Remove(ctx, object.bucket, object.path); err != nil {
			slog.Warn("clean up upload staging", "task", object.task, "error", err)
			continue
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE document_upload_task SET staging_path=NULL
   WHERE task_code=? AND staging_path=? AND status IN (2,4)`, object.task, object.path); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) cleanupOrphanObjects(ctx context.Context, cutoff time.Time) error {
	bucket := s.cfg.MinIOBucket
	return s.objects.Walk(ctx, bucket, "staging/", func(path string, modified time.Time) error {
		if modified.IsZero() || modified.After(cutoff) {
			return nil
		}
		var referenced bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM document_upload_task
		 WHERE bucket_name=? AND staging_path=?)`, bucket, path).Scan(&referenced)
		if err != nil || referenced {
			return err
		}
		return s.objects.Remove(ctx, bucket, path)
	})
}

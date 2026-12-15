package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
)

const (
	mutationProcessing = iota
	mutationSucceeded
	mutationFailed
	mutationPending
)

var mutationConflict = agent.CapabilityError{Code: "IDEMPOTENCY_CONFLICT", Message: "The same runId and callId identify a different request"}
var mutationUnscheduled = errors.New("legacy capability reservation has no upload")

type capabilityMutationRecord struct {
	name, fingerprint                   string
	status                              int
	document, previous, version, target sql.NullInt64
	failureCode, failureMessage         sql.NullString
	leaseExpired                        bool
}

type capabilityMutationResult struct {
	DocumentID        int64  `json:"documentId"`
	PreviousVersionID *int64 `json:"previousVersionId,omitempty"`
	VersionID         int64  `json:"versionId"`
}

func mutationFingerprint(args json.RawMessage) (string, error) {
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil {
		return "", err
	}
	var canonical bytes.Buffer
	encoder := json.NewEncoder(&canonical)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return digestBytes(bytes.TrimSuffix(canonical.Bytes(), []byte{10})), nil
}

func digestBytes(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func readMutation(ctx context.Context, q queries, req agent.CapabilityRequest, suffix string) (capabilityMutationRecord, error) {
	var record capabilityMutationRecord
	err := q.QueryRowContext(ctx, `SELECT capability,request_fingerprint,status,document_id,previous_version_id,version_id,
  target_version_no,error_code,error_message,(lease_until IS NULL OR lease_until<=NOW())
  FROM capability_mutation_record WHERE run_id=? AND call_id=?`+suffix,
		req.RunID, req.CallID).Scan(&record.name, &record.fingerprint, &record.status, &record.document, &record.previous,
		&record.version, &record.target, &record.failureCode, &record.failureMessage, &record.leaseExpired)
	return record, err
}

func (r capabilityMutationRecord) recoverableReservation() bool {
	return r.leaseExpired && (r.status == mutationProcessing || (r.status == mutationPending && r.failureCode.Valid))
}

func (s *Server) capabilityMutation(ctx context.Context, run agent.Run, req agent.CapabilityRequest) (any, error) {
	if err := s.authorizeCapability(ctx, run, "WRITE_DENIED"); err != nil {
		return nil, err
	}
	fingerprint, err := mutationFingerprint(req.Args)
	if err != nil {
		return nil, badCapabilityArgs
	}
	record, err := readMutation(ctx, s.db, req, "")
	if err == nil && (record.name != req.Name || record.fingerprint != fingerprint) {
		return nil, mutationConflict
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	var args struct {
		ParentFolderID, DocumentID, ExpectedVersionID int64
		Title                                         string
		Content                                       *string
	}
	if json.Unmarshal(req.Args, &args) != nil || args.Content == nil || int64(len(*args.Content)) > s.cfg.MaxUploadBytes {
		return nil, badCapabilityArgs
	}
	create := req.Name == "create_document"
	if create && (args.ParentFolderID <= 0 || strings.TrimSpace(args.Title) == "") {
		return nil, badCapabilityArgs
	}
	if !create && (args.DocumentID <= 0 || args.ExpectedVersionID <= 0) {
		return nil, badCapabilityArgs
	}
	hash := digestBytes([]byte(*args.Content))
	recoverReservation := false
	if err == nil {
		result, resolveErr := s.resolveMutation(ctx, run, req, record, fingerprint, hash)
		if !errors.Is(resolveErr, mutationUnscheduled) {
			return result, resolveErr
		}
		recoverReservation = true
	}

	docCode := resourceCode("doc_")
	var name string
	if create {
		name, err = documentFileName(args.Title, true)
		if err != nil {
			return nil, capabilityBusinessError(err)
		}
	} else {
		err = s.db.QueryRowContext(ctx, `SELECT document_code FROM document WHERE id=? AND workspace_id=? AND owner_user_id=?`,
			args.DocumentID, run.WorkspaceID, run.UserID).Scan(&docCode)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, capabilityDocumentMissing
		}
		if err != nil {
			return nil, err
		}
	}
	task, err := s.stageDocument(ctx, docCode, markdownType, strings.NewReader(*args.Content), int64(len(*args.Content)))
	if err != nil {
		return nil, capabilityBusinessError(err)
	}
	retained := false
	defer func() {
		if !retained {
			s.removeObject(task.bucket, task.staging.String)
		}
	}()
	err = s.treeTransaction(ctx, run.WorkspaceID, func(ctx context.Context, tx *sql.Tx) error {
		existing, err := readMutation(ctx, tx, req, " FOR UPDATE")
		recoverExisting := err == nil && recoverReservation && existing.name == req.Name &&
			existing.fingerprint == fingerprint && existing.recoverableReservation()
		if err == nil && !recoverExisting {
			record = existing
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		task.creator = run.UserID
		record = capabilityMutationRecord{name: req.Name, fingerprint: fingerprint, status: mutationPending}
		if create {
			task.version = 1
			task.target = versionPath(run.WorkspaceID, docCode, task.version)
			err = insertDocumentUpload(ctx, tx, uploadRequest{parent: args.ParentFolderID, owner: run.UserID, workspace: run.WorkspaceID,
				name: name, platform: true, key: "agent:" + digestBytes([]byte(run.ID+":"+req.CallID))}, docCode, &task)
		} else {
			if err := lockDocument(ctx, tx, run.WorkspaceID, docCode); err != nil {
				return err
			}
			doc, lookupErr := activeDocument(ctx, tx, run.WorkspaceID, docCode)
			if lookupErr != nil {
				return lookupErr
			}
			if err := checkVersion(ctx, tx, doc, args.ExpectedVersionID); err != nil {
				return err
			}
			task.document, task.version = *doc.ID, *doc.VersionNo+1
			task.target = versionPath(run.WorkspaceID, docCode, task.version)
			record.previous = sql.NullInt64{Int64: args.ExpectedVersionID, Valid: true}
			err = insertEditUpload(ctx, tx, task, "")
		}
		if err != nil {
			return err
		}
		record.document = sql.NullInt64{Int64: task.document, Valid: true}
		record.target = sql.NullInt64{Int64: task.version, Valid: true}
		if recoverExisting {
			_, err = tx.ExecContext(ctx, `UPDATE capability_mutation_record SET status=?,document_id=?,
   previous_version_id=?,target_version_no=?,execution_token=NULL,lease_until=NULL,error_code=NULL,error_message=NULL
   WHERE run_id=? AND call_id=?`, mutationPending, record.document, record.previous, record.target, run.ID, req.CallID)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO capability_mutation_record
   (run_id,call_id,capability,request_fingerprint,status,document_id,previous_version_id,target_version_no)
   VALUES (?,?,?,?,?,?,?,?)`, run.ID, req.CallID, req.Name, fingerprint, mutationPending, record.document, record.previous, record.target)
		}
		// A lost COMMIT acknowledgement can still leave the upload pointing at staging.
		retained = err == nil
		return err
	})
	if errors.Is(err, versionConflict) {
		return nil, agent.CapabilityError{Code: "VERSION_CONFLICT", Message: "The document has changed"}
	}
	if errors.Is(err, docMissing) || errors.Is(err, versionMissing) {
		return nil, capabilityDocumentMissing
	}
	if err != nil {
		return nil, capabilityBusinessError(err)
	}
	result, err := s.resolveMutation(ctx, run, req, record, fingerprint, hash)
	if errors.Is(err, mutationUnscheduled) {
		return nil, mutationPendingError(req.Name)
	}
	return result, err
}

func mutationPendingError(name string) agent.CapabilityError {
	code := "DOCUMENT_UPDATE_PENDING"
	if name == "create_document" {
		code = "DOCUMENT_CREATE_PENDING"
	}
	return agent.CapabilityError{Code: code, Message: "The original document upload is pending"}
}

func (s *Server) resolveMutation(ctx context.Context, run agent.Run, req agent.CapabilityRequest, record capabilityMutationRecord, fingerprint, hash string) (any, error) {
	if record.name != req.Name || record.fingerprint != fingerprint {
		return nil, mutationConflict
	}
	result := capabilityMutationResult{DocumentID: record.document.Int64, VersionID: record.version.Int64}
	if record.previous.Valid {
		result.PreviousVersionID = &record.previous.Int64
	}
	switch record.status {
	case mutationSucceeded:
		return result, nil
	case mutationFailed:
		return nil, agent.CapabilityError{Code: record.failureCode.String, Message: record.failureMessage.String}
	}
	pending := mutationPendingError(req.Name)
	if req.Name == "create_document" {
		if !record.document.Valid {
			// Java persisted the create receipt before attaching its document.
			err := s.db.QueryRowContext(ctx, `SELECT id FROM document WHERE workspace_id=? AND owner_user_id=? AND idempotency_key=?`,
				run.WorkspaceID, run.UserID, "agent:"+digestBytes([]byte(run.ID+":"+req.CallID))).Scan(&result.DocumentID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			record.document = sql.NullInt64{Int64: result.DocumentID, Valid: err == nil}
		}
	}
	if !record.document.Valid || !record.target.Valid {
		if record.recoverableReservation() && !record.document.Valid {
			return nil, mutationUnscheduled
		}
		return nil, pending
	}
	var taskCode string
	var taskStatus int
	var taskHash string
	err := s.db.QueryRowContext(ctx, `SELECT t.task_code,t.status,t.content_hash FROM document_upload_task t
  JOIN document d ON d.id=t.document_id
  WHERE t.document_id=? AND t.version_no=? AND d.workspace_id=? AND d.owner_user_id=?`,
		record.document, record.target, run.WorkspaceID, run.UserID).Scan(&taskCode, &taskStatus, &taskHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	missingTask := errors.Is(err, sql.ErrNoRows)
	if err == nil && !strings.EqualFold(taskHash, hash) {
		return nil, mutationConflict
	}
	if err == nil && taskStatus == 0 {
		if _, err := s.executeUpload(ctx, taskCode, ""); err != nil {
			return nil, err
		}
	}
	if taskStatus == 4 {
		failure := agent.CapabilityError{Code: "DOCUMENT_UPLOAD_FAILED", Message: "The original document upload failed"}
		_, err = s.db.ExecContext(ctx, `UPDATE capability_mutation_record SET status=?,error_code=?,error_message=?,
   execution_token=NULL,lease_until=NULL WHERE run_id=? AND call_id=? AND request_fingerprint=? AND status IN (0,3)`,
			mutationFailed, failure.Code, failure.Message, run.ID, req.CallID, fingerprint)
		if err != nil {
			return nil, err
		}
		return nil, failure
	}
	var actualHash string
	err = s.db.QueryRowContext(ctx, `SELECT id,content_hash FROM document_version WHERE document_id=? AND version_no=?`,
		record.document, record.target).Scan(&result.VersionID, &actualHash)
	if errors.Is(err, sql.ErrNoRows) {
		if missingTask && req.Name == "update_document" && record.recoverableReservation() {
			return nil, mutationUnscheduled
		}
		return nil, pending
	}
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(actualHash, hash) {
		return nil, mutationConflict
	}
	_, err = s.db.ExecContext(ctx, `UPDATE capability_mutation_record SET status=?,version_id=?,document_id=?,
  error_code=NULL,error_message=NULL,execution_token=NULL,lease_until=NULL
  WHERE run_id=? AND call_id=? AND request_fingerprint=? AND status IN (0,3)`,
		mutationSucceeded, result.VersionID, result.DocumentID, run.ID, req.CallID, fingerprint)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// harnessMutationReceipt resolves the original outcome without staging or
// executing an upload. A pending receipt is also reported as pending.
func (s *Server) harnessMutationReceipt(ctx context.Context, req agent.CapabilityRequest) (agent.CapabilityResult, bool, error) {
	if req.Name != "create_document" && req.Name != "update_document" {
		return agent.CapabilityResult{}, false, nil
	}
	record, err := readMutation(ctx, s.db, req, "")
	if errors.Is(err, sql.ErrNoRows) {
		return agent.CapabilityResult{}, false, nil
	}
	if err != nil {
		return agent.CapabilityResult{}, false, err
	}
	fingerprint, err := mutationFingerprint(req.Args)
	if err != nil || record.name != req.Name || record.fingerprint != fingerprint {
		return agent.CapabilityResult{}, false, mutationConflict
	}
	result := agent.CapabilityResult{Status: "FAILED"}
	data := capabilityMutationResult{DocumentID: record.document.Int64, VersionID: record.version.Int64}
	if record.previous.Valid {
		data.PreviousVersionID = &record.previous.Int64
	}
	switch record.status {
	case mutationSucceeded:
		result.Status, result.Data = "SUCCEEDED", data
	case mutationFailed:
		result.Error = &agent.CapabilityError{Code: record.failureCode.String, Message: record.failureMessage.String}
	default:
		// The upload worker may have committed the immutable version before the
		// capability caller could update the receipt. Verify that version by hash.
		if record.document.Valid && record.target.Valid {
			var args struct{ Content *string }
			if err := json.Unmarshal(req.Args, &args); err != nil || args.Content == nil {
				return agent.CapabilityResult{}, false, mutationConflict
			}
			var hash string
			err := s.db.QueryRowContext(ctx, `SELECT id,content_hash FROM document_version WHERE document_id=? AND version_no=?`,
				record.document, record.target).Scan(&data.VersionID, &hash)
			if err == nil && strings.EqualFold(hash, digestBytes([]byte(*args.Content))) {
				result.Status, result.Data = "SUCCEEDED", data
				return result, true, nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return agent.CapabilityResult{}, false, err
			}
		}
		pending := mutationPendingError(req.Name)
		result.Status, result.Error = "INCOMPLETE", &pending
	}
	return result, true, nil
}

package rag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	jobLeaseSeconds   = 120
	maxFailures       = 3
	retryDelaySeconds = 60
)

var errLeaseLost = errors.New("index job lease lost")
var errStaleInput = errors.New("document index input superseded")

type IndexInput struct {
	WorkspaceID, DocumentID, VersionID, Revision int64
}

// Register records both rows in the transaction that activates the document input.
func Register(ctx context.Context, tx *sql.Tx, input IndexInput) error {
	var version int64
	err := tx.QueryRowContext(ctx, `SELECT version_no FROM document_version WHERE id=? AND document_id=?`,
		input.VersionID, input.DocumentID).Scan(&version)
	if err != nil {
		return err
	}
	requestKey := fmt.Sprintf("auto:%d:%d:%d", input.DocumentID, version, input.Revision)
	job := newID("idx_")
	if _, err := tx.ExecContext(ctx, `INSERT INTO knowledge_index_job
		(job_code,request_key,workspace_id,document_id,version_no,index_input_revision,job_type,status,created_at,updated_at)
		VALUES (?,?,?,?,?,?,0,0,UTC_TIMESTAMP(),UTC_TIMESTAMP())
		ON DUPLICATE KEY UPDATE id=id`, job, requestKey, input.WorkspaceID, input.DocumentID, version, input.Revision); err != nil {
		return err
	}
	// The new code selects only the row inserted by this registration. Existing
	// requests retain their original outbox state, including SENT.
	_, err = tx.ExecContext(ctx, `INSERT INTO knowledge_index_outbox_event
		(event_code,job_code,status,created_at,updated_at)
		SELECT ?,job_code,0,UTC_TIMESTAMP(),UTC_TIMESTAMP() FROM knowledge_index_job
		WHERE request_key=? AND job_code=?`, newID("knowledge_index_"), requestKey, job)
	return err
}

func newID(prefix string) string { return prefix + strings.ReplaceAll(uuid.NewString(), "-", "") }

type OutboxEvent struct{ Code, JobCode, Token string }

func (s *Service) ClaimOutbox(ctx context.Context) (OutboxEvent, error) {
	event := OutboxEvent{Token: newID("")}
	err := transact(ctx, s.DB, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT o.event_code,o.job_code FROM knowledge_index_outbox_event o
			WHERE ((o.status=0 AND (o.failure_reason IS NULL OR o.updated_at<=UTC_TIMESTAMP()-INTERVAL 2 SECOND))
				OR (o.status=2 AND (o.publishing_lease_until IS NULL OR o.publishing_lease_until<=UTC_TIMESTAMP())))
			AND EXISTS (SELECT 1 FROM knowledge_index_job j WHERE j.job_code=o.job_code AND j.status=0
				AND (j.next_retry_at IS NULL OR j.next_retry_at<=UTC_TIMESTAMP()))
			ORDER BY o.id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&event.Code, &event.JobCode); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE knowledge_index_outbox_event SET status=2,publishing_token=?,
			publishing_lease_until=UTC_TIMESTAMP()+INTERVAL 30 SECOND,updated_at=UTC_TIMESTAMP()
			WHERE event_code=?`, event.Token, event.Code)
		return err
	})
	return event, err
}

func (s *Service) FinishOutbox(ctx context.Context, event OutboxEvent, sent bool) error {
	var reason *string
	if !sent {
		reason = new("RabbitMQ publish was unconfirmed or returned")
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE knowledge_index_outbox_event
		SET status=?,publishing_token=NULL,publishing_lease_until=NULL,failure_reason=?,updated_at=UTC_TIMESTAMP()
		WHERE event_code=? AND publishing_token=? AND status=2 AND publishing_lease_until>UTC_TIMESTAMP()`,
		sent, reason, event.Code, event.Token)
	// A fast consumer can reset this row for retry before the publisher commits
	// its confirmation. The publishing token prevents overwriting that reset.
	return err
}

type job struct {
	ID, Workspace, Document, Version, Revision int64
	Code, Token                                string
}

func (s *Service) claimJob(ctx context.Context, code string) (job, error) {
	j := job{Code: code, Token: newID("")}
	err := transact(ctx, s.DB, func(tx *sql.Tx) error {
		if err := changed(tx.ExecContext(ctx, `UPDATE knowledge_index_job SET status=1,worker_token=?,
			running_lease_until=TIMESTAMPADD(SECOND,?,UTC_TIMESTAMP()),updated_at=UTC_TIMESTAMP()
			WHERE job_code=? AND status=0 AND (next_retry_at IS NULL OR next_retry_at<=UTC_TIMESTAMP())`,
			j.Token, jobLeaseSeconds, j.Code)); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT id,workspace_id,document_id,version_no,index_input_revision
			FROM knowledge_index_job WHERE job_code=?`, j.Code).Scan(&j.ID, &j.Workspace, &j.Document, &j.Version, &j.Revision)
	})
	return j, err
}

const liveJob = `status=1 AND worker_token=? AND running_lease_until>UTC_TIMESTAMP()`

func (s *Service) renew(ctx context.Context, j job) error {
	return changed(s.DB.ExecContext(ctx, `UPDATE knowledge_index_job
		SET running_lease_until=TIMESTAMPADD(SECOND,?,UTC_TIMESTAMP()),updated_at=UTC_TIMESTAMP()
		WHERE job_code=? AND `+liveJob, jobLeaseSeconds, j.Code, j.Token))
}

// In a single-table MySQL UPDATE, later assignments see changed columns.
// Both decisions must read the old retry_count before it is incremented.
const recordFailure = `UPDATE knowledge_index_job SET
	status=CASE WHEN retry_count+1>=? THEN 3 ELSE 0 END,
	next_retry_at=CASE WHEN retry_count+1>=? THEN NULL ELSE TIMESTAMPADD(SECOND,?,UTC_TIMESTAMP()) END,
	retry_count=retry_count+1,worker_token=NULL,running_lease_until=NULL,
	failure_reason=?,updated_at=UTC_TIMESTAMP() WHERE job_code=? AND `

const expiredJob = `status=1 AND (running_lease_until IS NULL OR running_lease_until<=UTC_TIMESTAMP())`

func (s *Service) failJob(ctx context.Context, code, token, reason string, expired bool) error {
	predicate := liveJob
	args := []any{maxFailures, maxFailures, retryDelaySeconds, truncate(reason, 512), code, token}
	if expired {
		predicate = expiredJob
		args = args[:len(args)-1]
	}
	var retries int64
	err := transact(ctx, s.DB, func(tx *sql.Tx) error {
		if err := changed(tx.ExecContext(ctx, recordFailure+predicate, args...)); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE knowledge_index_outbox_event o JOIN knowledge_index_job j ON j.job_code=o.job_code
			SET o.status=0,o.publishing_token=NULL,o.publishing_lease_until=NULL,o.failure_reason=NULL,o.updated_at=UTC_TIMESTAMP()
			WHERE o.job_code=? AND j.status=0`, code)
		if err == nil {
			retries, _ = result.RowsAffected()
		}
		return err
	})
	if err == nil {
		s.metrics.retries.Add(uint64(retries))
		if expired {
			s.metrics.preemptions.Add(1)
		}
	}
	return err
}

func (s *Service) Recover(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT job_code FROM knowledge_index_job WHERE `+expiredJob+
		` ORDER BY running_lease_until,id LIMIT 100`)
	if err != nil {
		return err
	}
	var codes []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			rows.Close()
			return err
		}
		codes = append(codes, code)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var failure error
	for _, code := range codes {
		if err := s.failJob(ctx, code, "", "worker lease expired", true); err != nil && !errors.Is(err, errLeaseLost) {
			failure = errors.Join(failure, err)
		}
	}
	// Also pick up Java-created retries and confirmed deliveries discarded by a
	// broker or consumer before the job could be claimed.
	_, err = s.DB.ExecContext(ctx, `UPDATE knowledge_index_outbox_event SET status=0,failure_reason=NULL,updated_at=UTC_TIMESTAMP()
		WHERE status=1 AND updated_at<=UTC_TIMESTAMP()-INTERVAL 60 SECOND AND EXISTS (
		SELECT 1 FROM knowledge_index_job j WHERE j.job_code=knowledge_index_outbox_event.job_code AND j.status=0
		AND (j.next_retry_at IS NULL OR j.next_retry_at<=UTC_TIMESTAMP())) ORDER BY id LIMIT 100`)
	return errors.Join(failure, err)
}

func truncate(text string, n int) string {
	text = strings.ToValidUTF8(text, "�")
	for i := range text {
		if n == 0 {
			return text[:i]
		}
		n--
	}
	return text
}

func changed(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errLeaseLost
	}
	return nil
}

func transact(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// The heartbeat owns cancellation so every stage receives the same lease-bound
// context. A bounded renewal leaves time before the prior lease can expire.
func withHeartbeat(ctx context.Context, interval time.Duration, renew func(context.Context) error, work func(context.Context) error) (error, error) {
	leaseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-leaseCtx.Done():
				done <- nil
				return
			case <-ticker.C:
				timeout, stop := context.WithTimeout(leaseCtx, interval)
				err := renew(timeout)
				stop()
				if err != nil {
					if leaseCtx.Err() != nil {
						err = nil
					}
					cancel()
					done <- err
					return
				}
			}
		}
	}()
	workErr := work(leaseCtx)
	cancel()
	return workErr, <-done
}

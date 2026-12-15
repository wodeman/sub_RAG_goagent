package rag

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func mockService(t *testing.T) (*Service, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		db.Close()
	})
	return &Service{DB: db, Config: DefaultEmbeddingConfig(), Bucket: "bucket"}, mock
}

type prefixedID string

func (p prefixedID) Match(v driver.Value) bool {
	s, ok := v.(string)
	return ok && strings.HasPrefix(s, string(p)) && len(s) == len(p)+32
}

func TestRegisterSharesMutationTransaction(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "commit", true: "outbox failure rolls back"}[fail], func(t *testing.T) {
			s, mock := mockService(t)
			mock.ExpectBegin()
			mock.ExpectExec("UPDATE document").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery("SELECT version_no FROM document_version").WithArgs(99, 22).
				WillReturnRows(sqlmock.NewRows([]string{"version_no"}).AddRow(3))
			mock.ExpectExec("INSERT INTO knowledge_index_job").WithArgs(prefixedID("idx_"), "auto:22:3:8", 5, 22, 3, 8).
				WillReturnResult(sqlmock.NewResult(23, 1))
			outbox := mock.ExpectExec("INSERT INTO knowledge_index_outbox_event").
				WithArgs(prefixedID("knowledge_index_"), "auto:22:3:8", prefixedID("idx_"))
			if fail {
				outbox.WillReturnError(errors.New("outbox unavailable"))
				mock.ExpectRollback()
			} else {
				outbox.WillReturnResult(sqlmock.NewResult(24, 1))
				mock.ExpectCommit()
			}
			err := transact(t.Context(), s.DB, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(t.Context(), "UPDATE document SET index_input_revision=8 WHERE id=22"); err != nil {
					return err
				}
				return Register(t.Context(), tx, IndexInput{WorkspaceID: 5, DocumentID: 22, VersionID: 99, Revision: 8})
			})
			if (err != nil) != fail {
				t.Fatalf("registration returned %v", err)
			}
		})
	}
}

func TestFailureAndExpiryUseSameAtomicThirdAttemptThreshold(t *testing.T) {
	s, mock := mockService(t)
	// MySQL evaluates single-table SET left to right. Assert the complete
	// assignment order and bound threshold for both failure paths.
	const ordered = `UPDATE knowledge_index_job SET
		status=CASE WHEN retry_count+1>=? THEN 3 ELSE 0 END,
		next_retry_at=CASE WHEN retry_count+1>=? THEN NULL ELSE TIMESTAMPADD(SECOND,?,UTC_TIMESTAMP()) END,
		retry_count=retry_count+1,worker_token=NULL,running_lease_until=NULL,
		failure_reason=?,updated_at=UTC_TIMESTAMP() WHERE job_code=? AND `
	mock.ExpectBegin()
	mock.ExpectExec("^"+regexp.QuoteMeta(ordered+`status=1 AND worker_token=? AND running_lease_until>UTC_TIMESTAMP()`)+"$").
		WithArgs(3, 3, 60, "embedding failed", "job", "token").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE knowledge_index_outbox_event .* j.status=0").WithArgs("job").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if err := s.failJob(t.Context(), "job", "token", "embedding failed", false); err != nil {
		t.Fatal(err)
	}

	mock.ExpectQuery("SELECT job_code FROM knowledge_index_job WHERE " + regexp.QuoteMeta(expiredJob)).
		WillReturnRows(sqlmock.NewRows([]string{"job_code"}).AddRow("job"))
	mock.ExpectBegin()
	mock.ExpectExec("^"+regexp.QuoteMeta(ordered+`status=1 AND (running_lease_until IS NULL OR running_lease_until<=UTC_TIMESTAMP())`)+"$").
		WithArgs(3, 3, 60, "worker lease expired", "job").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE knowledge_index_outbox_event .* j.status=0").WithArgs("job").
		WillReturnResult(sqlmock.NewResult(0, 0)) // the terminal job stays unscheduled
	mock.ExpectCommit()
	mock.ExpectExec("UPDATE knowledge_index_outbox_event SET status=0.*status=1").WillReturnResult(sqlmock.NewResult(0, 0))
	if err := s.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}

	mock.ExpectBegin()
	mock.ExpectExec("UPDATE knowledge_index_job").WithArgs(3, 3, 60, "late failure", "job", "old").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	if err := s.failJob(t.Context(), "job", "old", "late failure", false); !errors.Is(err, errLeaseLost) {
		t.Fatalf("late writer should lose retry CAS: %v", err)
	}
	if retries, preemptions := s.metrics.retries.Load(), s.metrics.preemptions.Load(); retries != 1 || preemptions != 1 {
		t.Fatalf("committed worker counters: retries=%d preemptions=%d", retries, preemptions)
	}
}

func TestHeartbeatRenewsAndCancelsOnLoss(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	renewals := 0
	workErr, renewErr := withHeartbeat(ctx, 5*time.Millisecond, func(ctx context.Context) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		renewals++
		if renewals == 3 {
			return errLeaseLost
		}
		return nil
	}, func(work context.Context) error {
		<-work.Done()
		return work.Err()
	})
	if renewals != 3 || !errors.Is(workErr, context.Canceled) || !errors.Is(renewErr, errLeaseLost) || ctx.Err() != nil {
		t.Fatalf("renewals=%d work=%v renew=%v parent=%v", renewals, workErr, renewErr, ctx.Err())
	}
}

func TestRenewChecksTokenAndUnexpiredLease(t *testing.T) {
	s, mock := mockService(t)
	for _, affected := range []int64{1, 0} {
		mock.ExpectExec("UPDATE knowledge_index_job SET running_lease_until=.*"+regexp.QuoteMeta(liveJob)).
			WithArgs(120, "job", "owner").WillReturnResult(sqlmock.NewResult(0, affected))
		err := s.renew(t.Context(), job{Code: "job", Token: "owner"})
		if (affected == 1 && err != nil) || (affected == 0 && !errors.Is(err, errLeaseLost)) {
			t.Fatalf("renewal with %d changed rows: %v", affected, err)
		}
	}
}

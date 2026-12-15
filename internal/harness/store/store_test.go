package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestAppendIncrementsSequenceAndDeduplicatesEventKey(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := MySQL{DB: db}
	ctx := context.Background()
	event := Event{SessionID: "session", RunID: "run", Type: "text_delta", Payload: []byte(`{"delta":"x"}`)}
	appendNew := func(key string, last int64) {
		t.Helper()
		event.Key = key
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT last_event_seq FROM workspace_conversation WHERE conversation_id=\\? FOR UPDATE").
			WithArgs("session").WillReturnRows(sqlmock.NewRows([]string{"last_event_seq"}).AddRow(last))
		mock.ExpectQuery("SELECT .* FROM harness_session_event WHERE session_id=\\? AND event_key=\\?").
			WithArgs("session", key).WillReturnError(sql.ErrNoRows)
		mock.ExpectExec("INSERT INTO harness_session_event").
			WithArgs("session", last+1, key, "run", "text_delta", []byte(event.Payload), sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("UPDATE workspace_conversation SET last_event_seq=\\?").WithArgs(last+1, "session").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		got, inserted, err := s.Append(ctx, event)
		if err != nil || !inserted || got.Seq != last+1 {
			t.Fatalf("append: %+v %v %v", got, inserted, err)
		}
	}
	appendNew("one", 0)
	appendNew("two", 1)
	event.Key = "one"
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT last_event_seq FROM workspace_conversation WHERE conversation_id=\\? FOR UPDATE").
		WithArgs("session").WillReturnRows(sqlmock.NewRows([]string{"last_event_seq"}).AddRow(2))
	mock.ExpectQuery("SELECT .* FROM harness_session_event WHERE session_id=\\? AND event_key=\\?").
		WithArgs("session", "one").WillReturnRows(sqlmock.NewRows([]string{"session", "seq", "key", "run", "type", "payload", "created"}).
		AddRow("session", 1, "one", "run", "text_delta", []byte(event.Payload), time.Now()))
	mock.ExpectCommit()
	got, inserted, err := s.Append(ctx, event)
	if err != nil || inserted || got.Seq != 1 {
		t.Fatalf("duplicate append: %+v %v %v", got, inserted, err)
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

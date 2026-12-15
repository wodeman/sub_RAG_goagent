package workspace

import (
	"context"
	"testing"

	"github.com/wodeman/sub_RAG_goagent/internal/rag"

	"github.com/DATA-DOG/go-sqlmock"
	amqp "github.com/rabbitmq/amqp091-go"
)

func TestIndexOutboxConfirmAndReturnFence(t *testing.T) {
	for _, routed := range []bool{true, false} {
		t.Run(map[bool]string{true: "confirmed", false: "returned despite ack"}[routed], func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			repo := indexOutbox{&rag.Service{DB: db}}
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT o.event_code,o.job_code FROM knowledge_index_outbox_event").
				WillReturnRows(sqlmock.NewRows([]string{"event_code", "job_code"}).AddRow("event", "idx_job"))
			mock.ExpectExec("UPDATE knowledge_index_outbox_event SET status=2").
				WithArgs(sqlmock.AnyArg(), "event").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()
			var reason any
			if !routed {
				reason = "RabbitMQ publish was unconfirmed or returned"
			}
			mock.ExpectExec("UPDATE knowledge_index_outbox_event SET status=.*publishing_token=.*status=2").
				WithArgs(routed, reason, "event", sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
			confirms := make(chan amqp.Confirmation, 1)
			returns := make(chan amqp.Return, 1)
			confirms <- amqp.Confirmation{DeliveryTag: 1, Ack: true}
			if !routed {
				returns <- amqp.Return{MessageId: "event", ReplyCode: 312, ReplyText: "NO_ROUTE"}
			}
			err = dispatchOutbox(t.Context(), repo, publishFunc(func(ctx context.Context, event outboxEvent) error {
				if event.code != "event" || event.task != "idx_job" || event.token == "" {
					t.Fatalf("bad outbox claim: %+v", event)
				}
				return awaitPublish(ctx, confirms, returns, 1, event.code)
			}))
			if (err == nil) != routed {
				t.Fatalf("routed=%v error=%v", routed, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

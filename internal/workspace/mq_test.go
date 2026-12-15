package workspace

import (
	"context"
	"errors"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

type outboxStub struct {
	event          outboxEvent
	finished, sent bool
}

func (r *outboxStub) Claim(context.Context) (outboxEvent, error) { return r.event, nil }

func (r *outboxStub) Finish(_ context.Context, event outboxEvent, sent bool) error {
	if event != r.event {
		return errors.New("incorrect outbox owner or event")
	}
	r.finished, r.sent = true, sent
	return nil
}

type publishFunc func(context.Context, outboxEvent) error

func (f publishFunc) Publish(ctx context.Context, event outboxEvent) error { return f(ctx, event) }

func TestOutboxDispatchRequiresConfirmWithoutReturn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ack      *amqp.Confirmation
		returned bool
		wantSent bool
		closed   bool
	}{
		{name: "routed", ack: &amqp.Confirmation{DeliveryTag: 1, Ack: true}, wantSent: true},
		{name: "ack_and_return", ack: &amqp.Confirmation{DeliveryTag: 1, Ack: true}, returned: true},
		{name: "nack", ack: &amqp.Confirmation{DeliveryTag: 1}},
		{name: "wrong_sequence", ack: &amqp.Confirmation{DeliveryTag: 99, Ack: true}},
		{name: "return_without_ack", returned: true},
		{name: "closed_return_listener", ack: &amqp.Confirmation{DeliveryTag: 1, Ack: true}, closed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 20 {
				repo := &outboxStub{event: outboxEvent{"event", "task", "token"}}
				confirms, returns := make(chan amqp.Confirmation, 1), make(chan amqp.Return, 1)
				if tc.ack != nil {
					confirms <- *tc.ack
				}
				if tc.returned {
					returns <- amqp.Return{MessageId: "event", ReplyCode: 312, ReplyText: "NO_ROUTE"}
				}
				if tc.closed {
					close(returns)
				}
				err := dispatchOutbox(t.Context(), repo, publishFunc(func(ctx context.Context, event outboxEvent) error {
					return awaitPublish(ctx, confirms, returns, 1, event.code)
				}))
				if !repo.finished || repo.sent != tc.wantSent || (err == nil) != tc.wantSent {
					t.Fatalf("dispatch: finished=%t sent=%t error=%v", repo.finished, repo.sent, err)
				}
			}
		})
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	if err := awaitPublish(ctx, make(chan amqp.Confirmation), make(chan amqp.Return), 1, "event"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timer result: %v", err)
	}
}

func TestDecodeJavaUploadMessage(t *testing.T) {
	task, err := decodeTaskCode(amqp.Delivery{ContentType: "application/json", Body: []byte(`"upload_abc"`)})
	if err != nil || task != "upload_abc" {
		t.Fatalf("decode Java event body: %q %v", task, err)
	}
	if _, err := decodeTaskCode(amqp.Delivery{ContentType: "application/json", Body: []byte(`{"taskCode":"abc"}`)}); err == nil {
		t.Fatal("accepted a message outside the Java contract")
	}
}

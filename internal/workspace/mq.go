package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	uploadExchange   = "hex.workspace.document.exchange"
	uploadQueue      = "hex.workspace.document.upload.queue"
	uploadRoutingKey = "document.upload.requested"
)

type outboxEvent struct{ code, task, token string }

type OutboxRepository interface {
	Claim(context.Context) (outboxEvent, error)
	Finish(context.Context, outboxEvent, bool) error
}

type UploadPublisher interface {
	Publish(context.Context, outboxEvent) error
}

type mysqlOutbox struct{ db *sql.DB }

func (r mysqlOutbox) Claim(ctx context.Context) (outboxEvent, error) {
	event := outboxEvent{token: code("")}
	err := transaction(ctx, r.db, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT event_code,task_code FROM document_upload_outbox_event
   WHERE (status=0 AND (failure_reason IS NULL OR updated_at<=DATE_SUB(NOW(),INTERVAL 2 SECOND)))
   OR (status=2 AND publishing_lease_until<=NOW()) ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&event.code, &event.task)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE document_upload_outbox_event SET status=2,publishing_token=?,
   publishing_lease_until=DATE_ADD(NOW(),INTERVAL 30 SECOND) WHERE event_code=?`, event.token, event.code)
		return err
	})
	return event, err
}

func (r mysqlOutbox) Finish(ctx context.Context, event outboxEvent, sent bool) error {
	var reason *string
	if !sent {
		text := "RabbitMQ 未确认消息成功路由"
		reason = &text
	}
	result, err := r.db.ExecContext(ctx, `UPDATE document_upload_outbox_event SET status=?,failure_reason=?,
  publishing_token=NULL,publishing_lease_until=NULL WHERE event_code=? AND publishing_token=? AND status=2`,
		sent, reason, event.code, event.token)
	return requireChanged(result, err, errors.New("outbox publish lease lost"))
}

func dispatchOutbox(ctx context.Context, repo OutboxRepository, publisher UploadPublisher) error {
	claimCtx, stopClaim := context.WithTimeout(ctx, 5*time.Second)
	event, err := repo.Claim(claimCtx)
	stopClaim()
	if err != nil {
		return err
	}
	publishCtx, stopPublish := context.WithTimeout(ctx, 5*time.Second)
	publishErr := publisher.Publish(publishCtx, event)
	stopPublish()

	finishCtx, stopFinish := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stopFinish()
	return errors.Join(publishErr, repo.Finish(finishCtx, event, publishErr == nil))
}

type amqpPublisher struct {
	channel   *amqp.Channel
	confirms  <-chan amqp.Confirmation
	returns   <-chan amqp.Return
	interrupt func()
	topology  brokerTopology
}

func (p amqpPublisher) Publish(ctx context.Context, event outboxEvent) error {
	stop := context.AfterFunc(ctx, p.interrupt)
	defer stop()
	body, err := json.Marshal(event.task)
	if err != nil {
		return err
	}
	seq := p.channel.GetNextPublishSeqNo()
	if err := p.channel.PublishWithContext(ctx, p.topology.exchange, p.topology.routingKey, true, false, amqp.Publishing{
		ContentType: "application/json", ContentEncoding: "UTF-8", DeliveryMode: amqp.Persistent,
		MessageId: event.code, CorrelationId: event.code, Body: body,
	}); err != nil {
		return err
	}
	return awaitPublish(ctx, p.confirms, p.returns, seq, event.code)
}

func awaitPublish(ctx context.Context, confirms <-chan amqp.Confirmation, returns <-chan amqp.Return, sequence uint64, eventCode string) error {
	select {
	case returned, open := <-returns:
		return publishReturnError(returned, open, eventCode)
	case confirmation, open := <-confirms:
		if !open || !confirmation.Ack || confirmation.DeliveryTag != sequence {
			return fmt.Errorf("publish confirmation missing or negative for %s", eventCode)
		}
		// RabbitMQ sends basic.return before basic.ack for mandatory unroutable
		// messages. amqp091-go delivers them to separate buffered channels, so
		// select may read the ack first even when the return is already queued.
		select {
		case returned, open := <-returns:
			return publishReturnError(returned, open, eventCode)
		default:
			return nil
		}
	case <-ctx.Done():
		return ctx.Err()
	}
}

func publishReturnError(returned amqp.Return, open bool, eventCode string) error {
	if !open {
		return errors.New("publish return channel closed")
	}
	return fmt.Errorf("RabbitMQ returned publish %s (message %s): %d %s", eventCode, returned.MessageId, returned.ReplyCode, returned.ReplyText)
}

func (s *Server) RunUploads(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.maintainUploads(ctx)
	}()
	defer func() { <-done }()
	for ctx.Err() == nil {
		if err := s.runUploadBroker(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("upload broker disconnected", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *Server) maintainUploads(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	cleanup := time.NewTicker(time.Minute)
	defer cleanup.Stop()
	orphans := time.NewTicker(time.Hour)
	defer orphans.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := s.recoverUploads(bounded)
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("recover upload tasks", "error", err)
			}
		case <-cleanup.C:
			bounded, cancel := context.WithTimeout(ctx, 25*time.Second)
			err := s.cleanupUploads(bounded)
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("clean up upload tasks", "error", err)
			}
		case <-orphans.C:
			bounded, cancel := context.WithTimeout(ctx, time.Minute)
			err := s.cleanupOrphanObjects(bounded, time.Now().Add(-24*time.Hour))
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("clean up orphaned staging objects", "error", err)
			}
		}
	}
}

func (s *Server) runUploadBroker(ctx context.Context) error {
	return runTaskBroker(ctx, s.cfg.RabbitMQURL, brokerTopology{uploadExchange, uploadQueue, uploadRoutingKey},
		mysqlOutbox{s.db}, func(ctx context.Context, task string) error {
			_, err := s.executeUpload(ctx, task, "")
			return err
		})
}

type brokerTopology struct{ exchange, queue, routingKey string }

func runTaskBroker(ctx context.Context, address string, topology brokerTopology, repo OutboxRepository,
	execute func(context.Context, string) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stopClose func() bool
	var socket net.Conn
	defer func() {
		if stopClose != nil {
			stopClose()
		}
		if socket != nil {
			socket.Close()
		}
	}()
	conn, err := amqp.DialConfig(address, amqp.Config{
		Heartbeat: 10 * time.Second,
		Dial: func(network, address string) (net.Conn, error) {
			dialer := net.Dialer{Timeout: 5 * time.Second}
			raw, err := dialer.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			socket = raw
			stopClose = context.AfterFunc(ctx, func() { raw.Close() })
			if err := raw.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return nil, err
			}
			return raw, nil
		},
	})
	if err != nil {
		return err
	}
	defer func() { conn.CloseDeadline(time.Now().Add(2 * time.Second)) }()
	interrupt := func() { socket.Close() }
	setupTimeout := time.AfterFunc(10*time.Second, interrupt)
	defer setupTimeout.Stop()
	channel, err := conn.Channel()
	if err != nil {
		return err
	}
	if err := channel.ExchangeDeclare(topology.exchange, "topic", true, false, false, false, nil); err != nil {
		return err
	}
	if _, err := channel.QueueDeclare(topology.queue, true, false, false, false, nil); err != nil {
		return err
	}
	if err := channel.QueueBind(topology.queue, topology.routingKey, topology.exchange, false, nil); err != nil {
		return err
	}
	if err := channel.Qos(1, 0, false); err != nil {
		return err
	}
	if err := channel.Confirm(false); err != nil {
		return err
	}
	publisher := amqpPublisher{
		channel: channel, confirms: channel.NotifyPublish(make(chan amqp.Confirmation, 1)),
		returns: channel.NotifyReturn(make(chan amqp.Return, 1)), interrupt: interrupt, topology: topology,
	}
	deliveries, err := channel.ConsumeWithContext(ctx, topology.queue, "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	setupTimeout.Stop()
	consumerResult := make(chan error, 1)
	consumerDone := make(chan struct{})
	go func() {
		defer close(consumerDone)
		consumerResult <- consumeTasks(ctx, deliveries, execute)
	}()
	defer func() {
		cancel()
		<-consumerDone
	}()
	publishTimer := time.NewTimer(0)
	defer publishTimer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-consumerResult:
			return err
		case <-publishTimer.C:
			err := dispatchOutbox(ctx, repo, publisher)
			switch {
			case err == nil:
				publishTimer.Reset(0)
			case errors.Is(err, sql.ErrNoRows):
				publishTimer.Reset(time.Second)
			default:
				return err
			}
		}
	}
}

func consumeTasks(ctx context.Context, deliveries <-chan amqp.Delivery, execute func(context.Context, string) error) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case delivery, open := <-deliveries:
			if !open {
				return errors.New("task consumer channel closed")
			}
			task, err := decodeTaskCode(delivery)
			if err != nil {
				slog.Warn("discard malformed task delivery", "error", err)
				if err := delivery.Reject(false); err != nil {
					return err
				}
				continue
			}
			if err := execute(ctx, task); err != nil {
				return err // closing the channel requeues the unacked delivery
			}
			if err := delivery.Ack(false); err != nil {
				return err
			}
		}
	}
}

func decodeTaskCode(delivery amqp.Delivery) (string, error) {
	var task string
	if strings.HasPrefix(delivery.ContentType, "text/plain") {
		task = string(delivery.Body)
	} else if err := json.Unmarshal(delivery.Body, &task); err != nil {
		return "", err
	}
	if strings.TrimSpace(task) != task || task == "" || len(task) > 64 {
		return "", invalid
	}
	return task, nil
}

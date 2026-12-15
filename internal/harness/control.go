package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/loop"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/recovery"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
)

type controls struct {
	status    agent.Status
	after     int64
	pending   []agent.Command
	cancelled bool
	cancel    context.CancelCauseFunc
	read      func(context.Context, int64) ([]store.Event, error)
	project   func(context.Context, string, string) error
	record    func(context.Context, string, string, any) error
}

func (r *Runtime) newControls(run agent.Run, cancel context.CancelCauseFunc) *controls {
	return &controls{status: run.Status, cancel: cancel,
		read: func(ctx context.Context, after int64) ([]store.Event, error) {
			rows, err := r.service.Store.DB.QueryContext(ctx, `SELECT seq,event_key,event_type,payload
    FROM harness_session_event WHERE session_id=? AND run_id=? AND seq>? AND event_type IN
    ('pause_command','resume_command','steer_command','continue_command','cancel_command','control_applied','steer_message')
    ORDER BY seq LIMIT 128`, run.ConversationID, run.ID, after)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var events []store.Event
			for rows.Next() {
				event := store.Event{RunID: run.ID}
				if err := rows.Scan(&event.Seq, &event.Key, &event.Type, &event.Payload); err != nil {
					return nil, err
				}
				events = append(events, event)
			}
			return events, rows.Err()
		},
		project: func(ctx context.Context, kind, command string) error { return r.project(ctx, run, kind, "", command) },
		record: func(ctx context.Context, key, kind string, payload any) error {
			_, _, err := r.append(ctx, run, key, kind, payload)
			return err
		},
	}
}

func (c *controls) refresh(ctx context.Context) error {
	for {
		events, err := c.read(ctx, c.after)
		if err != nil {
			return err
		}
		for _, event := range events {
			switch event.Type {
			case "cancel_command":
				c.cancelled = true
				c.cancel(loop.ErrCancelled)
			case "control_applied", "steer_message":
				prefix := event.RunID + ":applied:"
				if event.Type == "steer_message" {
					prefix = event.RunID + ":steer:"
				}
				id := strings.TrimPrefix(event.Key, prefix)
				for i, cmd := range c.pending {
					if cmd.ID == id {
						c.pending = append(c.pending[:i], c.pending[i+1:]...)
						break
					}
				}
			default:
				var cmd agent.Command
				if err := recovery.Decode(event, &cmd); err != nil {
					return err
				}
				c.pending = append(c.pending, cmd)
			}
			c.after = event.Seq
		}
		if len(events) < 128 {
			return nil
		}
	}
}

func (c *controls) continueRun(ctx context.Context) error {
	for _, cmd := range c.pending {
		if cmd.Type == "ContinueRun" {
			if err := c.project(ctx, "AgentRunContinued", cmd.ID); err != nil {
				return err
			}
			c.status = agent.Running
			return nil
		}
	}
	return nil
}

func (c *controls) gate(ctx context.Context, inject bool) ([]provider.Message, error) {
	if err := c.refresh(ctx); err != nil {
		return nil, err
	}
	if c.cancelled {
		return nil, loop.ErrCancelled
	}
	var messages []provider.Message
	for _, cmd := range c.pending {
		switch cmd.Type {
		case "PauseRun":
			if c.status != agent.Paused {
				if err := c.project(ctx, "AgentRunPaused", cmd.ID); err != nil {
					return nil, err
				}
				c.status = agent.Paused
				return nil, loop.ErrPaused
			}
			if err := c.record(ctx, "applied:"+cmd.ID, "control_applied", nil); err != nil {
				return nil, err
			}
		case "ResumeRun":
			if c.status == agent.Paused {
				if err := c.project(ctx, "AgentRunResumed", cmd.ID); err != nil {
					return nil, err
				}
				c.status = agent.Running
			} else if err := c.record(ctx, "applied:"+cmd.ID, "control_applied", nil); err != nil {
				return nil, err
			}
		case "SteerRun":
			if inject && c.status != agent.Paused {
				var input struct{ Instruction string }
				if err := json.Unmarshal(cmd.Payload, &input); err != nil {
					return nil, fmt.Errorf("invalid persisted steering %s: %w", cmd.ID, err)
				}
				msg := provider.Message{Role: "user", Content: input.Instruction}
				if err := c.record(ctx, "steer:"+cmd.ID, "steer_message", msg); err != nil {
					return nil, err
				}
				messages = append(messages, msg)
			}
		}
	}
	if c.status == agent.Paused {
		return nil, loop.ErrPaused
	}
	return messages, nil
}

// Only the phase watcher reads controls while a model/tool phase is active.
// Stop joins it before the executor processes a safe boundary.
func (c *controls) phase(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	check := func() {
		if err := c.refresh(ctx); err != nil {
			cancel(err)
			return
		}
		for _, cmd := range c.pending {
			if cmd.Type == "PauseRun" {
				cancel(loop.ErrPauseRequested)
				return
			}
		}
		for _, cmd := range c.pending {
			if cmd.Type == "SteerRun" {
				cancel(loop.ErrSteered)
				return
			}
		}
	}
	check()
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(pollInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				check()
			}
		}
	}()
	return ctx, func() { cancel(nil); <-done }
}

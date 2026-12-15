package harness

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
)

const eventBuffer = 64

func (r *Runtime) Events(ctx context.Context, id string) (io.ReadCloser, error) {
	return r.EventsAfter(ctx, id, 0)
}

func (r *Runtime) EventsAfter(ctx context.Context, id string, after int64) (io.ReadCloser, error) {
	run, err := r.run(ctx, id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	reader, writer := io.Pipe()
	frames := make(chan string, eventBuffer)
	go func() {
		defer cancel()
		defer writer.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case frame, ok := <-frames:
				if !ok {
					return
				}
				if _, err := io.WriteString(writer, frame); err != nil {
					return
				}
			}
		}
	}()
	go func() {
		<-ctx.Done()
		reader.Close()
	}()
	go r.tail(ctx, run, after, frames)
	return reader, nil
}

// Each reader tails committed events independently. A client cannot block
// another reader or a run. Overflow closes its stream and permits a replay.
func offerFrame(frames chan<- string, frame string) bool {
	select {
	case frames <- frame:
		return true
	default:
		return false
	}
}

func (r *Runtime) tail(ctx context.Context, run agent.Run, after int64, frames chan<- string) {
	defer close(frames)
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for {
		events, err := r.events.Events(ctx, run.ConversationID, run.ID, after, eventBuffer/2)
		if err != nil || (len(events) == 0 && run.Status.Terminal()) {
			return
		}
		for _, event := range events {
			after = event.Seq
			frame, end, err := r.render(ctx, event)
			if err != nil || (frame != "" && !offerFrame(frames, frame)) || end {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (r *Runtime) render(ctx context.Context, event store.Event) (string, bool, error) {
	switch event.Type {
	case "lifecycle":
		var lifecycle agent.LifecycleEvent
		if err := json.Unmarshal(event.Payload, &lifecycle); err != nil {
			return "", false, err
		}
		return fmt.Sprintf("id: %d\n", event.Seq) + strings.TrimPrefix(agent.LifecycleSSE(lifecycle), fmt.Sprintf("id: %d\n", lifecycle.Sequence)), lifecycle.Type == "AgentRunSucceeded" || lifecycle.Type == "AgentRunFailed" || lifecycle.Type == "AgentRunCancelled", nil
	case "permission_requested":
		var p agent.PermissionRequest
		if err := json.Unmarshal(event.Payload, &p); err != nil {
			return "", false, err
		}
		status, _, err := r.permissionReceipt(ctx, p.RunID, p.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		if err != nil || status != 0 {
			return "", false, err
		}
		return agent.PermissionSSE(p), false, nil
	case "text_delta", "tool_started", "tool_finished", "usage", "permission_closed":
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return "", false, err
		}
		return agent.EventFrame(event.RunID, event.Key, "harness", event.Type, event.Seq, event.CreatedAt, payload), false, nil
	default:
		return "", false, nil
	}
}

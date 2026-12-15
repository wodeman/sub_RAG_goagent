package harness

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
)

type burstingEvents struct{ store.Store }

func (burstingEvents) Events(_ context.Context, session, run string, after int64, limit int) ([]store.Event, error) {
	batch := make([]store.Event, limit)
	for i := range batch {
		batch[i] = store.Event{SessionID: session, RunID: run, Seq: after + int64(i) + 1, Type: "text_delta", Payload: []byte(`{"delta":"ok"}`)}
	}
	return batch, nil
}

func TestSlowSSEClientCannotBlockTail(t *testing.T) {
	runtime := Runtime{events: burstingEvents{}}
	frames := make(chan string, eventBuffer)
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { runtime.tail(ctx, agent.Run{ID: "run", ConversationID: "session"}, 0, frames); close(done) }()
	// Leave the reader idle while the durable event source delivers a burst.
	select {
	case <-done:
		if len(frames) != eventBuffer {
			t.Fatalf("buffer contains %d frames", len(frames))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow client blocked event tail")
	}
	count := 0
	for range frames {
		count++
	}
	if count != eventBuffer {
		t.Fatalf("received %d frames", count)
	}
}

type cursorEvents struct{ store.Store }

func (cursorEvents) Events(_ context.Context, session, run string, after int64, _ int) ([]store.Event, error) {
	if after >= 2 {
		return nil, nil
	}
	return []store.Event{{SessionID: session, RunID: run, Seq: 2, Type: "text_delta", Payload: []byte(`{"delta":"remaining"}`)}}, nil
}

func TestTailStartsAfterTranscriptCursor(t *testing.T) {
	runtime := Runtime{events: cursorEvents{}}
	frames := make(chan string, eventBuffer)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	runtime.tail(ctx, agent.Run{ID: "run", ConversationID: "session", Status: agent.Succeeded}, 1, frames)
	frame, ok := <-frames
	if !ok || !strings.Contains(frame, "remaining") {
		t.Fatalf("expected remaining delta, got %q", frame)
	}
	if _, ok := <-frames; ok {
		t.Fatal("stream continued past the terminal snapshot")
	}
}

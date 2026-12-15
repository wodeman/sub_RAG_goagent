package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type frame struct {
	body         string
	sequence     int64
	terminal     bool
	quiescent    bool
	permissionID string
}

type Hub struct {
	mu          sync.Mutex
	subscribers map[string]map[chan frame]struct{}
}

func (h *Hub) subscribe(run string) (<-chan frame, func()) {
	ch := make(chan frame, 64)
	h.mu.Lock()
	if h.subscribers == nil {
		h.subscribers = make(map[string]map[chan frame]struct{})
	}
	if h.subscribers[run] == nil {
		h.subscribers[run] = make(map[chan frame]struct{})
	}
	h.subscribers[run][ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.subscribers[run], ch)
		if len(h.subscribers[run]) == 0 {
			delete(h.subscribers, run)
		}
	}
}

func (h *Hub) publish(run string, event frame) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subscribers[run] {
		select {
		case ch <- event:
		default:
			// Disconnect slow clients. They can re-read the durable projection.
			delete(h.subscribers[run], ch)
			close(ch)
		}
	}
}

func EventFrame(run, id, stream, kind string, seq int64, created time.Time, payload map[string]any) string {
	data, _ := json.Marshal(map[string]any{
		"eventId": id, "integrationRunId": run, "streamId": stream, "type": kind,
		"sequence": seq, "createdAt": created, "payload": payload,
	})
	return fmt.Sprintf("event: %s\ndata: %s\n\n", kind, data)
}

func lifecycleFrame(run, id string, sequence int64, status Status, created time.Time, code, message *string) frame {
	body := EventFrame(run, id, "ws-lifecycle", "lifecycle", sequence, created,
		map[string]any{"status": status, "eventId": id, "sequence": sequence, "occurredAt": created, "failureCode": code, "failureMessage": message})
	return frame{sequence: sequence, terminal: status.Terminal(),
		quiescent: status.Terminal() || status == Paused || status == Incomplete, body: fmt.Sprintf("id: %d\n%s", sequence, body)}
}

func LifecycleSSE(event LifecycleEvent) string {
	status, _ := lifecycleStatus(event.Type)
	return lifecycleFrame(event.RunID, event.ID, event.Sequence, status, event.OccurredAt, event.Payload.FailureCode, event.Payload.FailureMessage).body
}

func PermissionSSE(p PermissionRequest) string { return permissionFrame(p).body }

func permissionFrame(p PermissionRequest) frame {
	return frame{permissionID: p.ID, body: EventFrame(p.RunID, "permission:"+p.RunID+":"+p.ID, "ws-permission", "permission_requested", 0, p.CreatedAt,
		map[string]any{"requestId": p.ID, "toolName": p.Tool, "description": p.Description})}
}

func (s *Service) Stream(w http.ResponseWriter, r *http.Request, user int64) error {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	id := r.PathValue("runId")
	local, unsubscribe := s.Hub.subscribe(id)
	defer unsubscribe()
	run, err := s.Store.OwnedRun(ctx, id, user)
	if err != nil {
		return err
	}
	runtime, err := s.runtimeFor(ctx, run.ConversationID)
	if err != nil {
		return err
	}
	if localRuntime, ok := runtime.(replayRuntime); ok {
		var after int64
		if value := r.URL.Query().Get("afterSeq"); value != "" {
			after, err = strconv.ParseInt(value, 10, 64)
			if err != nil || after < 0 {
				return ErrInvalid
			}
		}
		upstream, err := localRuntime.EventsAfter(ctx, id, after)
		if err != nil {
			return ErrUnavailable
		}
		defer upstream.Close()
		writeEventStream(ctx, w, upstream, nil, nil, 10*time.Second)
		return nil
	}
	upstream, err := runtime.Events(ctx, id)
	if err != nil && !run.Status.Terminal() {
		return ErrUnavailable
	}
	if upstream != nil {
		defer upstream.Close()
	}
	initial := []frame{}
	if run.Sequence > 0 || run.Status.Terminal() {
		var eventID string
		err := s.Store.DB.QueryRowContext(ctx, `SELECT event_id FROM agent_run_lifecycle_event
   WHERE run_id=? AND sequence=?`, id, run.Sequence).Scan(&eventID)
		if err != nil {
			eventID = fmt.Sprintf("projection:%s:%d", id, run.Sequence)
		}
		initial = append(initial, lifecycleFrame(id, eventID, run.Sequence, run.Status, run.CreatedAt, run.FailureCode, run.FailureMessage))
	}
	if !run.Status.Terminal() {
		pending, err := s.Store.pendingPermissions(ctx, id)
		if err != nil {
			return err
		}
		for _, p := range pending {
			initial = append(initial, permissionFrame(p))
		}
	}
	writeEventStream(ctx, w, upstream, local, initial, 10*time.Second)
	return nil
}

func writeEventStream(ctx context.Context, w http.ResponseWriter, upstream io.Reader, local <-chan frame, initial []frame, heartbeat time.Duration) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	// Each frame gets its own write deadline. A healthy idle stream can outlive
	// the HTTP server's ordinary request write timeout.
	write := func(value string) bool {
		_ = controller.SetWriteDeadline(time.Now().Add(20 * time.Second))
		_, err := io.WriteString(w, value)
		return err == nil && controller.Flush() == nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w.WriteHeader(http.StatusOK)
	if controller.Flush() != nil {
		return
	}
	var sequence int64
	var terminal, quiescent bool
	permissions := make(map[string]struct{})
	forward := func(event frame) bool {
		if event.sequence > 0 && event.sequence <= sequence {
			return true
		}
		if event.permissionID != "" {
			if _, seen := permissions[event.permissionID]; seen || terminal {
				return true
			}
			permissions[event.permissionID] = struct{}{}
		}
		if event.sequence > 0 {
			sequence = event.sequence
		}
		terminal = terminal || event.terminal
		if event.sequence > 0 || event.terminal {
			quiescent = event.quiescent
		}
		return write(event.body)
	}
	for _, event := range initial {
		if !forward(event) {
			return
		}
	}
	if upstream == nil {
		return
	}
	runtime := make(chan string)
	go readFrames(ctx, upstream, runtime)
	timer := time.NewTimer(heartbeat)
	defer timer.Stop()
	var closing <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-closing:
			return
		case event, ok := <-runtime:
			if !ok {
				if local == nil {
					return
				}
				// Hexgent can close the stream before posting its authoritative callback.
				if quiescent {
					return
				}
				runtime = nil
				grace := time.NewTimer(3 * time.Second)
				defer grace.Stop()
				closing = grace.C
				continue
			}
			if !write(event) {
				return
			}
		case event, ok := <-local:
			if !ok || !forward(event) {
				return
			}
			if runtime == nil && quiescent {
				return
			}
		case <-timer.C:
			if !write(": heartbeat\n\n") {
				return
			}
		}
		timer.Reset(heartbeat)
	}
}

func readFrames(ctx context.Context, source io.Reader, frames chan<- string) {
	defer close(frames)
	scanner := bufio.NewScanner(source)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	var block strings.Builder
	for scanner.Scan() {
		line := scanner.Text()
		if line != "" {
			if block.Len()+len(line) > 2<<20 {
				return
			}
			block.WriteString(line)
			block.WriteByte('\n')
			continue
		}
		if block.Len() == 0 {
			continue
		}
		block.WriteByte('\n')
		select {
		case <-ctx.Done():
			return
		case frames <- block.String():
			block.Reset()
		}
	}
}

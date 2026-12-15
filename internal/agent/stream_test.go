package agent

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSSEFlushesFramesAndEmitsIdleHeartbeat(t *testing.T) {
	upstream, writer := io.Pipe()
	defer writer.Close()
	defer upstream.Close()
	events := make(chan frame, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeEventStream(r.Context(), w, upstream, events, nil, 40*time.Millisecond)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal(resp.Header)
	}
	read := bufio.NewReader(resp.Body)
	next := func() string {
		t.Helper()
		for {
			var value strings.Builder
			for {
				line, err := read.ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				if line == "\n" {
					break
				}
				value.WriteString(line)
			}
			if value.Len() > 0 {
				return value.String()
			}
		}
	}
	if got := next(); got != ": heartbeat\n" {
		t.Fatalf("idle: %q", got)
	}
	_, err = io.WriteString(writer, "id: 1\r\nevent: text_delta\r\ndata: {\"type\":\"text_delta\"}\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	for {
		got := next()
		if got == ": heartbeat\n" {
			continue
		}
		if got != "id: 1\nevent: text_delta\ndata: {\"type\":\"text_delta\"}\n" {
			t.Fatalf("runtime frame: %q", got)
		}
		break
	}
	writer.Close()
	events <- lifecycleFrame("run-1", "e2", 2, Succeeded, time.Now(), nil, nil)
	for {
		got := next()
		if got == ": heartbeat\n" {
			continue
		}
		if !strings.Contains(got, `"status":"SUCCEEDED"`) {
			t.Fatalf("callback frame: %q", got)
		}
		break
	}
	if _, err := read.ReadByte(); err != io.EOF {
		t.Fatalf("expected upstream EOF, got %v", err)
	}
}

func TestRuntimeHistoryAndStreamUseWorkspaceRunIdentity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer integration" {
			t.Error("wrong token")
		}
		switch r.URL.Path {
		case "/internal/v1/runtime/runs/run-1/messages":
			w.Write([]byte(`{"integrationRunId":"run-1","messages":[{"sequence":12,"role":"user","content":"hello","createdAt":"2026-12-10T00:00:00Z"}]}`))
		case "/internal/v1/runtime/runs/run-1/events":
			if r.Header.Get("Accept") != "text/event-stream" {
				t.Error("wrong Accept")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte("data: {}\n\n"))
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := NewRuntime(server.URL, "integration", time.Second)
	messages, err := client.Messages(t.Context(), "run-1")
	if err != nil || len(messages) != 1 || messages[0].ID != "transcript-12" {
		t.Fatalf("%+v %v", messages, err)
	}
	stream, err := client.Events(t.Context(), "run-1")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	data, err := io.ReadAll(stream)
	if err != nil || string(data) != "data: {}\n\n" {
		t.Fatalf("%q %v", data, err)
	}
}

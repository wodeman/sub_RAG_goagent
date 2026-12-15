package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/config"
	"github.com/wodeman/sub_RAG_goagent/internal/workspace"
)

func main() {
	role := flag.String("role", "all", "process role: all, api, worker, or agent")
	flag.Parse()
	if err := run(*role); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func run(role string) error {
	switch role {
	case "all", "api", "worker", "agent":
	default:
		return fmt.Errorf("invalid --role %q", role)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load(workspace.ConfigPath())
	if err != nil {
		return err
	}

	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	app, err := workspace.Open(startup, cfg)
	cancel()
	if err != nil {
		return err
	}
	defer app.Close()
	index := app.ConfigureIndex()
	retrieval := app.ConfigureRetrieval(index)
	harness := app.ConfigureHarness()

	services, stopServices := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() { stopServices(); workers.Wait() }()
	if role == "worker" || role == "all" {
		workers.Go(func() { retrieval.Run(services) })
		workers.Go(func() { app.RunUploads(services) })
		workers.Go(func() { app.RunIndex(services, index) })
	}
	if role == "agent" || role == "all" {
		// The agent role needs the local BM25 refresh loop for search_workspace.
		if role == "agent" {
			workers.Go(func() { retrieval.Run(services) })
		}
		workers.Go(func() { harness.Run(services) })
	}
	if role == "worker" || role == "agent" {
		slog.Info("service running", "role", role)
		<-ctx.Done()
		return nil
	}
	return serve(ctx, cfg.Listen, app.Handler())
}

func serve(ctx context.Context, address string, handler http.Handler) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer listener.Close()
	server := &http.Server{
		Handler: handler, ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 2 * time.Minute, WriteTimeout: 2 * time.Minute, IdleTimeout: time.Minute,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	slog.Info("HTTP server listening", "address", listener.Addr())
	select {
	case err = <-done:
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err = server.Shutdown(shutdown); err != nil {
			server.Close()
		}
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

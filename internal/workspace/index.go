package workspace

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/config"
	"github.com/wodeman/sub_RAG_goagent/internal/rag"
)

var indexTopology = brokerTopology{
	exchange:   "hex.workspace.knowledge.exchange",
	queue:      "hex.workspace.knowledge.index.queue",
	routingKey: "knowledge.index.requested",
}

type indexHook struct{}

func (indexHook) Register(ctx context.Context, tx *sql.Tx, input DocumentIndexInput) error {
	return rag.Register(ctx, tx, rag.IndexInput(input))
}

func (s *Server) ConfigureIndex() *rag.Service {
	s.IndexHook = indexHook{}
	client := &http.Client{Timeout: 15 * time.Second}
	index := &rag.Service{
		DB: s.db, Objects: s.objects, Bucket: s.cfg.MinIOBucket, MaxSourceBytes: s.cfg.MaxUploadBytes,
		Config:   rag.DefaultEmbeddingConfig(),
		Embedder: rag.DashScope{URL: s.cfg.DashScopeURL, APIKey: s.cfg.DashScopeAPIKey, Client: client},
		Vectors:  rag.Qdrant{URL: s.cfg.QdrantURL, APIKey: s.cfg.QdrantAPIKey, Client: client},
	}
	if s.cfg.RAGProvider == config.RAGProviderSiliconFlow {
		index.Config = rag.SiliconFlowEmbeddingConfig()
		index.Embedder = rag.SiliconFlow{APIKey: s.cfg.SiliconFlowAPIKey, Client: client}
	}
	return index
}

type indexOutbox struct{ service *rag.Service }

func (r indexOutbox) Claim(ctx context.Context) (outboxEvent, error) {
	event, err := r.service.ClaimOutbox(ctx)
	return outboxEvent{event.Code, event.JobCode, event.Token}, err
}

func (r indexOutbox) Finish(ctx context.Context, event outboxEvent, sent bool) error {
	return r.service.FinishOutbox(ctx, rag.OutboxEvent{Code: event.code, JobCode: event.task, Token: event.token}, sent)
}

func (s *Server) RunIndex(ctx context.Context, service *rag.Service) {
	var maintenance sync.WaitGroup
	maintenance.Go(func() {
		indexMaintenance(ctx, 5*time.Second, 20*time.Second, "index recovery", service.Recover)
	})
	maintenance.Go(func() {
		indexMaintenance(ctx, time.Hour, 5*time.Minute, "generation cleanup", func(ctx context.Context) error {
			_, err := service.Cleanup(ctx)
			return err
		})
	})
	defer maintenance.Wait()

	for ctx.Err() == nil {
		if err := runTaskBroker(ctx, s.cfg.RabbitMQURL, indexTopology, indexOutbox{service}, service.RunJob); err != nil && ctx.Err() == nil {
			slog.Warn("index broker disconnected", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func indexMaintenance(ctx context.Context, interval, timeout time.Duration, name string, action func(context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		run, stop := context.WithTimeout(ctx, timeout)
		err := action(run)
		stop()
		if err != nil && ctx.Err() == nil {
			slog.Warn(name, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

package rag

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

var embeddingBounds = [...]float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 15}

type embeddingMetrics struct {
	buckets [len(embeddingBounds)]uint64
	count   uint64
	errors  uint64
	sum     float64
}

type indexMetrics struct {
	mu          sync.Mutex
	embedding   embeddingMetrics
	fallbacks   map[[2]string]uint64
	retries     atomic.Uint64
	preemptions atomic.Uint64
}

func (s *Service) embed(ctx context.Context, cfg EmbeddingConfig, texts []string) ([][]float32, error) {
	start := time.Now()
	vectors, err := s.Embedder.Embed(ctx, cfg, texts)
	if err == nil {
		err = validateVectors(vectors, len(texts), cfg.Dimension)
	}
	duration := time.Since(start).Seconds()
	m := &s.metrics
	m.mu.Lock()
	m.embedding.count++
	m.embedding.sum += duration
	if err != nil {
		m.embedding.errors++
	}
	for i, bound := range embeddingBounds {
		if duration <= bound {
			m.embedding.buckets[i]++
		}
	}
	m.mu.Unlock()
	return vectors, err
}

func (m *indexMetrics) recordFallback(stage, result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fallbacks == nil {
		m.fallbacks = make(map[[2]string]uint64)
	}
	m.fallbacks[[2]string{stage, result}]++
}

func writeMetric(w io.Writer, name, kind, help string, value uint64) {
	fmt.Fprintf(w, "# HELP %[1]s %[3]s\n# TYPE %[1]s %[2]s\n%[1]s %[4]d\n", name, kind, help, value)
}

func (s *RetrievalService) ServeMetrics(w http.ResponseWriter, r *http.Request) {
	m := &s.index.metrics
	m.mu.Lock()
	embedding := m.embedding
	var fallbacks [2][3]uint64
	stages, results := [...]string{"embedding", "qdrant"}, [...]string{"hits", "empty", "error"}
	for i, stage := range stages {
		for j, result := range results {
			fallbacks[i][j] = m.fallbacks[[2]string{stage, result}]
		}
	}
	m.mu.Unlock()
	s.sparse.mu.Lock()
	slots, ready := uint64(len(s.sparse.slots)), uint64(0)
	for _, slot := range s.sparse.slots {
		if slot.snapshot.Load() != nil && slot.lastError.Load() == nil {
			ready++
		}
	}
	s.sparse.mu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	var backlog, backlogUp uint64
	if s.index.DB != nil {
		err := s.index.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM knowledge_index_outbox_event o
			JOIN knowledge_index_job j ON j.job_code=o.job_code WHERE o.status IN (0,2) AND j.status=0`).Scan(&backlog)
		if err == nil {
			backlogUp = 1
		}
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	writeMetric(w, "hex_workspace_embedding_requests_total", "counter", "Completed embedding provider calls.", embedding.count)
	writeMetric(w, "hex_workspace_embedding_errors_total", "counter", "Failed embedding provider calls including invalid vectors.", embedding.errors)
	const latency = "hex_workspace_embedding_duration_seconds"
	fmt.Fprintf(w, "# HELP %[1]s Embedding provider latency in seconds.\n# TYPE %[1]s histogram\n", latency)
	for i, bound := range embeddingBounds {
		fmt.Fprintf(w, "%s_bucket{le=%q} %d\n", latency, fmt.Sprint(bound), embedding.buckets[i])
	}
	fmt.Fprintf(w, "%[1]s_bucket{le=\"+Inf\"} %[2]d\n%[1]s_sum %[3]g\n%[1]s_count %[2]d\n", latency, embedding.count, embedding.sum)

	const fallback = "hex_workspace_dense_fallback_total"
	fmt.Fprintf(w, "# HELP %[1]s Dense recall failures followed by sparse fallback.\n# TYPE %[1]s counter\n", fallback)
	for i, stage := range stages {
		for j, result := range results {
			fmt.Fprintf(w, "%s{stage=%q,result=%q} %d\n", fallback, stage, result, fallbacks[i][j])
		}
	}
	writeMetric(w, "hex_workspace_bm25_snapshot_slots", "gauge", "Allocated BM25 workspace slots.", slots)
	writeMetric(w, "hex_workspace_bm25_snapshots_ready", "gauge", "Loaded BM25 snapshots without refresh errors.", ready)
	writeMetric(w, "hex_workspace_index_outbox_backlog_up", "gauge", "Whether the outbox backlog could be read.", backlogUp)
	if backlogUp == 1 {
		writeMetric(w, "hex_workspace_index_outbox_backlog", "gauge", "Pending or publishing outbox events for queued index jobs.", backlog)
	}
	writeMetric(w, "hex_workspace_index_worker_retries_total", "counter", "Index outbox events requeued after a failed attempt.", m.retries.Load())
	writeMetric(w, "hex_workspace_index_worker_preemptions_total", "counter", "Expired index worker leases recovered.", m.preemptions.Load())
}

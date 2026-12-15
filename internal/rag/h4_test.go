package rag

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestHanBigramBM25(t *testing.T) {
	if got, want := bm25Terms("上VPN-2/3海，门禁管理 Z123 的 the"), map[string]int{
		"上": 1, "vpn-2/3": 1, "海": 1, "门禁": 1, "禁管": 1, "管理": 1, "z123": 1, "的": 1,
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tokens = %v, want %v", got, want)
	}
	chunks := []candidate{
		testCandidate(testState(20, 1), 0, "员工报销流程和审批期限", 0),
		testCandidate(testState(21, 1), 0, "网络访问 VPN 证书续期", 0),
		testCandidate(testState(22, 1), 0, "VPN connection instructions", 0),
		testCandidate(testState(23, 1), 0, "标记：甲。", 0),
	}
	idx := newBM25Index(chunks)
	for _, tc := range []struct {
		query string
		doc   int64
		old   int
	}{
		{"报销流程", 20, 0},
		{"VPN 证书续期", 21, 2},
		{"甲", 23, 0},
	} {
		oldMatches := 0
		tokens := bm25Token.FindAllString(strings.ToLower(tc.query), -1)
		for _, chunk := range chunks {
			for _, token := range bm25Token.FindAllString(strings.ToLower(chunk.Payload.Body), -1) {
				if slices.Contains(tokens, token) && !bm25Stop[token] {
					oldMatches++
					break
				}
			}
		}
		got := idx.search(tc.query, 10)
		if oldMatches != tc.old || len(got) == 0 || got[0].Payload.DocumentID != tc.doc {
			t.Fatalf("%q old=%d, new=%v", tc.query, oldMatches, got)
		}
		t.Logf("%q ASCII hits=%d, Han Bigram hits=%d, top document=%d", tc.query, oldMatches, len(got), got[0].Payload.DocumentID)
	}
}

func TestDenseFallbackRechecksMySQL(t *testing.T) {
	for _, stage := range []string{"embedding", "qdrant"} {
		t.Run(stage, func(t *testing.T) {
			index, mock := mockService(t)
			cfg := searchConfig()
			a, b := testState(20, 1), testState(21, 1)
			expectRetrievalState(mock, cfg, "")
			expectRetrievalState(mock, cfg, "?,?", a, b)
			expectRetrievalState(mock, cfg, "?,?", b)
			failure := errors.New("injected provider failure")
			index.Embedder = embedFunc(func(ctx context.Context, cfg EmbeddingConfig, texts []string) ([][]float32, error) {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > queryEmbeddingTimeout {
					t.Error("embedding is missing its independent deadline")
				}
				if stage == "embedding" {
					return nil, failure
				}
				return searchEmbedder{}.Embed(ctx, cfg, texts)
			})
			reranks := 0
			service := &RetrievalService{
				index: index, authority: mysqlRetrievalAuthority{index},
				sparse: newBM25(BM25Options{}, nil), rerankWeight: 1,
				reranker: stubReranker{true, func(texts []string) ([]float64, error) {
					reranks++
					return []float64{.9, .1}, nil
				}},
				dense: denseFunc(func(ctx context.Context, _ string, _ int64, _ []float32, _ int) ([]candidate, error) {
					deadline, ok := ctx.Deadline()
					if !ok || time.Until(deadline) > denseRecallTimeout || stage != "qdrant" {
						t.Error("unexpected Qdrant call or deadline")
					}
					return nil, context.DeadlineExceeded
				}),
			}
			service.sparse.prepare(10, cfg.ID).snapshot.Store(&bm25Snapshot{configID: cfg.ID, index: newBM25Index([]candidate{
				testCandidate(a, 0, "员工报销流程", 0), testCandidate(b, 0, "差旅报销流程", 0),
			})})
			result, err := service.search(t.Context(), 123, 10, "报销流程", SearchOptions{}, searchProfile{dense: true, sparse: true, rerank: true, trace: true})
			if err != nil || len(result.Hits) != 1 || result.Hits[0].DocumentID != b.id || reranks != 1 {
				t.Fatalf("fallback result=%+v err=%v reranks=%d", result, err, reranks)
			}
			if f := result.Diagnostics.DenseFailure; f == nil || f.Stage != stage || f.Reason == "" {
				t.Fatalf("missing failure trace: %+v", result.Diagnostics)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s failure: %d sparse candidates, 2 MySQL candidate checks, %d final hit", stage, len(result.Diagnostics.Sparse), len(result.Hits))
		})
	}
}

func TestDenseFailureWithoutFallback(t *testing.T) {
	for _, mode := range []string{"dense-only", "no sparse matches", "caller canceled"} {
		t.Run(mode, func(t *testing.T) {
			s := evaluationFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			failure := errors.New("injected Qdrant failure")
			s.dense = denseFunc(func(context.Context, string, int64, []float32, int) ([]candidate, error) {
				if mode == "caller canceled" {
					cancel()
				}
				return nil, failure
			})
			query, want := "query", failure
			if mode == "no sparse matches" {
				query = "报销流程"
			}
			if mode == "caller canceled" {
				want = context.Canceled
			}
			result, err := s.search(ctx, 123, 10, query, SearchOptions{}, searchProfile{dense: true, sparse: mode != "dense-only"})
			if !errors.Is(err, want) || len(result.Hits) != 0 {
				t.Fatalf("got %+v, %v, want %v", result.Hits, err, want)
			}
		})
	}
}

// Done signals when the waiter has registered with singleflight and entered its select.
type embeddingWaiter struct {
	context.Context
	entered chan<- struct{}
}

func (w embeddingWaiter) Done() <-chan struct{} {
	w.entered <- struct{}{}
	return w.Context.Done()
}

func runEmbeddingBurst(tb testing.TB) int32 {
	tb.Helper()
	ctx, stop := context.WithTimeout(tb.Context(), 3*time.Second)
	defer stop()
	first, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	entered, release := make(chan struct{}, 20), make(chan struct{})
	var calls atomic.Int32
	s := &RetrievalService{index: &Service{Embedder: embedFunc(func(ctx context.Context, cfg EmbeddingConfig, texts []string) ([][]float32, error) {
		calls.Add(1)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return searchEmbedder{}.Embed(ctx, cfg, texts)
		}
	})}}
	call := func(ctx context.Context, query string) error {
		vector, err := s.queryEmbedding(embeddingWaiter{ctx, entered}, searchConfig(), query)
		if err == nil && len(vector) != 2 {
			return fmt.Errorf("unexpected embedding dimension %d", len(vector))
		}
		return err
	}
	firstResult := make(chan error, 1)
	go func() { firstResult <- call(first, " 报销流程 ") }()
	wait := func() {
		select {
		case <-entered:
		case <-ctx.Done():
			tb.Fatal("timed out waiting for embedding subscriber")
		}
	}
	wait()
	var wg sync.WaitGroup
	others := make(chan error, 19)
	for range cap(others) {
		wg.Go(func() { others <- call(ctx, "报销流程") })
	}
	for range cap(others) {
		wait()
	}
	cancelFirst()
	if err := <-firstResult; !errors.Is(err, context.Canceled) {
		tb.Fatalf("first waiter returned %v", err)
	}
	close(release)
	wg.Wait()
	close(others)
	for err := range others {
		if err != nil {
			tb.Fatal(err)
		}
	}
	if n := calls.Load(); n != 1 {
		tb.Fatalf("20 callers made %d upstream embedding calls", n)
	}
	return calls.Load()
}

func TestQueryEmbeddingSingleflight(t *testing.T) {
	t.Logf("20 callers, %d upstream embedding call, 1 canceled waiter, 19 successful waiters", runEmbeddingBurst(t))
}

func BenchmarkQueryEmbeddingHotBurst(b *testing.B) {
	for b.Loop() {
		runEmbeddingBurst(b)
	}
	b.ReportMetric(20, "callers/op")
	b.ReportMetric(1, "upstream_calls/op")
}

func TestMetricsScrapeUsesReadOnlySnapshots(t *testing.T) {
	index, mock := mockService(t)
	index.Embedder = searchEmbedder{}
	s := &RetrievalService{index: index, sparse: newBM25(BM25Options{}, nil)}
	if _, err := s.queryEmbedding(t.Context(), searchConfig(), "query"); err != nil {
		t.Fatal(err)
	}
	index.Embedder = embedFunc(func(context.Context, EmbeddingConfig, []string) ([][]float32, error) {
		return [][]float32{{1}}, nil
	})
	if _, err := s.queryEmbedding(t.Context(), searchConfig(), "different query"); err == nil {
		t.Fatal("invalid vector passed validation")
	}
	index.metrics.recordFallback("embedding", "hits")
	s.sparse.slots[10] = &bm25Slot{workspaceID: 10}
	s.sparse.slots[10].snapshot.Store(&bm25Snapshot{index: newBM25Index(nil)})
	mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM knowledge_index_outbox_event").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(4))
	w := httptest.NewRecorder()
	s.ServeMetrics(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("scrape response = %d %v", w.Code, w.Header())
	}
	for _, line := range []string{
		"hex_workspace_embedding_requests_total 2", "hex_workspace_embedding_errors_total 1",
		`hex_workspace_embedding_duration_seconds_bucket{le="+Inf"} 2`,
		"hex_workspace_embedding_duration_seconds_count 2", `hex_workspace_dense_fallback_total{stage="embedding",result="hits"} 1`,
		"hex_workspace_bm25_snapshot_slots 1", "hex_workspace_bm25_snapshots_ready 1",
		"hex_workspace_index_outbox_backlog 4", "hex_workspace_index_outbox_backlog_up 1",
		"hex_workspace_index_worker_retries_total 0", "hex_workspace_index_worker_preemptions_total 0",
	} {
		if !strings.Contains(w.Body.String(), "\n"+line+"\n") {
			t.Errorf("scrape is missing %q", line)
		}
	}
	if len(s.sparse.slots) != 1 || len(s.sparse.pending) != 0 {
		t.Fatal("scraping metrics allocated a slot or scheduled a refresh")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

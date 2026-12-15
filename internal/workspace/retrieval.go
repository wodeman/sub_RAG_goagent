package workspace

import (
	"net/http"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/config"
	"github.com/wodeman/sub_RAG_goagent/internal/rag"
)

func (s *Server) ConfigureRetrieval(index *rag.Service) *rag.RetrievalService {
	vector := rag.Qdrant{URL: s.cfg.QdrantURL, APIKey: s.cfg.QdrantAPIKey, Client: &http.Client{Timeout: 15 * time.Second}}
	timeout := time.Duration(s.cfg.RerankTimeoutMS) * time.Millisecond
	var reranker rag.Reranker = rag.DashScopeReranker{
		Active: s.cfg.RerankEnabled, APIKey: s.cfg.RerankAPIKey, URL: s.cfg.RerankEndpoint, Model: s.cfg.RerankModel,
		Instruct: s.cfg.RerankInstruct, Timeout: timeout,
	}
	if s.cfg.RAGProvider == config.RAGProviderSiliconFlow {
		reranker = rag.SiliconFlowReranker{Active: s.cfg.RerankEnabled, APIKey: s.cfg.SiliconFlowAPIKey, Timeout: timeout}
	}
	s.Retrieval = rag.NewRetrievalService(index, vector, rag.BM25Options{
		Disabled: !s.cfg.HybridEnabled, MaxWorkspaces: int(s.cfg.BM25MaxWorkspaces), MaxChunks: int(s.cfg.BM25MaxChunks),
		MaxSourceChars: int(s.cfg.BM25MaxSourceChars), RefreshInterval: time.Duration(s.cfg.BM25RefreshMS) * time.Millisecond,
	}, reranker, s.cfg.RerankWeight)
	return s.Retrieval
}

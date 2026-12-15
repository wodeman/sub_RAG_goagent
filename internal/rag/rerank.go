package rag

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

type Reranker interface {
	Enabled() bool
	Scores(context.Context, string, []string) ([]float64, error)
}

type DashScopeReranker struct {
	Active                       bool
	APIKey, URL, Model, Instruct string
	Timeout                      time.Duration
	Client                       *http.Client
}

func (d DashScopeReranker) Enabled() bool { return d.Active && strings.TrimSpace(d.APIKey) != "" }

func (d DashScopeReranker) Scores(ctx context.Context, query string, documents []string) ([]float64, error) {
	if !d.Enabled() {
		return nil, ErrEvaluationNotReady
	}
	if d.URL == "" {
		d.URL = "https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank"
	}
	if d.Model == "" {
		d.Model = "qwen3-rerank"
	}
	if strings.TrimSpace(d.Instruct) == "" {
		d.Instruct = "Given a web search query, retrieve relevant passages that answer the query."
	}
	body := map[string]any{
		"model":      d.Model,
		"input":      map[string]any{"query": query, "documents": documents},
		"parameters": map[string]any{"top_n": len(documents), "return_documents": false, "instruct": d.Instruct},
	}
	return rerankScores(ctx, d.Client, d.URL, d.APIKey, d.Timeout, body, len(documents))
}

type SiliconFlowReranker struct {
	Active      bool
	APIKey, URL string
	Timeout     time.Duration
	Client      *http.Client
}

func (s SiliconFlowReranker) Enabled() bool { return s.Active && strings.TrimSpace(s.APIKey) != "" }

func (s SiliconFlowReranker) Scores(ctx context.Context, query string, documents []string) ([]float64, error) {
	if !s.Enabled() {
		return nil, ErrEvaluationNotReady
	}
	if s.URL == "" {
		s.URL = "https://api.siliconflow.cn/v1/rerank"
	}
	body := map[string]any{
		"model": "BAAI/bge-reranker-v2-m3", "query": query, "documents": documents, "top_n": len(documents),
	}
	return rerankScores(ctx, s.Client, s.URL, s.APIKey, s.Timeout, body, len(documents))
}

func rerankScores(ctx context.Context, client *http.Client, endpoint, key string, timeout time.Duration, body any, count int) ([]float64, error) {
	if timeout <= 0 {
		timeout = 800 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type providerScore struct {
		Index *int     `json:"index"`
		Score *float64 `json:"relevance_score"`
	}
	var result struct {
		Results []providerScore `json:"results"`
		Output  struct {
			Results []providerScore `json:"results"`
		} `json:"output"`
	}
	if _, err := requestJSON(ctx, client, http.MethodPost, endpoint, "Authorization", "Bearer "+key, body, &result); err != nil {
		return nil, err
	}
	if result.Results == nil {
		result.Results = result.Output.Results
	}
	if len(result.Results) != count {
		return nil, errors.New("rerank score count mismatch")
	}
	scores := make([]float64, count)
	seen := make([]bool, count)
	for _, row := range result.Results {
		if row.Index == nil || *row.Index < 0 || *row.Index >= len(scores) || seen[*row.Index] || row.Score == nil || !finite(*row.Score) {
			return nil, errors.New("invalid rerank score")
		}
		scores[*row.Index] = *row.Score
		seen[*row.Index] = true
	}
	return scores, nil
}

func (s *RetrievalService) rerankEnabled() bool { return s.reranker != nil && s.reranker.Enabled() }

func (s *RetrievalService) rerank(ctx context.Context, query string, hits []authorizedHit, raw bool, weight float64) ([]authorizedHit, []float64, error) {
	documents := make([]string, len(hits))
	for i, h := range hits {
		documents[i] = h.Content
		if !raw {
			documents[i] = "标题：" + h.Title + "\n章节：" + strings.Join(h.HeadingPath, " / ") + "\n正文：" + h.Content
		}
	}
	scores, err := s.reranker.Scores(ctx, query, documents)
	if err != nil {
		return nil, nil, err
	}
	if len(scores) != len(hits) {
		return nil, nil, errors.New("rerank score count mismatch")
	}
	order := make([]int, len(hits))
	for i, score := range scores {
		if !finite(score) {
			return nil, nil, errors.New("invalid rerank score")
		}
		order[i] = i
	}
	byScore := func(a, b int) int {
		if c := cmp.Compare(scores[b], scores[a]); c != 0 {
			return c
		}
		if c := cmp.Compare(hits[b].Score, hits[a].Score); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	}
	slices.SortFunc(order, byScore)
	if weight != 1 {
		positions := make([]int, len(order))
		for rank, i := range order {
			positions[i] = rank
		}
		blended := func(i int) float64 { return weight*float64(positions[i]) + (1-weight)*float64(i) }
		slices.SortFunc(order, func(a, b int) int {
			if c := cmp.Compare(blended(a), blended(b)); c != 0 {
				return c
			}
			return byScore(a, b)
		})
	}
	ranked := make([]authorizedHit, len(hits))
	rankedScores := make([]float64, len(hits))
	for rank, i := range order {
		ranked[rank], rankedScores[rank] = hits[i], scores[i]
	}
	return ranked, rankedScores, nil
}

package rag

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	queryEmbeddingTimeout = 5 * time.Second
	denseRecallTimeout    = 8 * time.Second
)

var (
	ErrRetrievalForbidden = errors.New("workspace is unavailable to this caller")
	ErrRetrievalInput     = errors.New("invalid retrieval request")
	ErrEvaluationNotReady = errors.New("evaluation corpus or reranker is unavailable")
)

type denseSearcher interface {
	Search(context.Context, string, int64, []float32, int) ([]candidate, error)
}

type retrievalAuthority interface {
	owner(context.Context, int64) (int64, error)
	state(context.Context, int64, int64, documentFilter) (EmbeddingConfig, map[int64]documentState, error)
}

type RetrievalService struct {
	index        *Service
	authority    retrievalAuthority
	dense        denseSearcher
	sparse       *BM25
	reranker     Reranker
	rerankWeight float64
	embeddings   singleflight.Group
}

func NewRetrievalService(index *Service, vector Qdrant, options BM25Options, reranker Reranker, weight float64) *RetrievalService {
	authority := mysqlRetrievalAuthority{index}
	if !finite(weight) || weight < 0 || weight > 1 {
		weight = 1
	}
	service := &RetrievalService{index: index, authority: authority, dense: vector, reranker: reranker, rerankWeight: weight}
	service.sparse = newBM25(options, service.loadSnapshot)
	return service
}

func (s *RetrievalService) Run(ctx context.Context) { s.sparse.Run(ctx) }

type SearchOptions struct {
	CandidateLimit int
	TopK           int
}

// Search returns authorized chunks in retrieval order. userID must come from the authenticated caller.
func (s *RetrievalService) Search(ctx context.Context, userID, workspaceID int64, query string, options SearchOptions) ([]Hit, error) {
	result, err := s.search(ctx, userID, workspaceID, query, options, searchProfile{dense: true, sparse: true, rerank: true})
	return result.Hits, err
}

type Hit struct {
	DocumentID   int64    `json:"documentId"`
	DocumentCode string   `json:"documentCode"`
	VersionID    int64    `json:"versionId"`
	VersionNo    int64    `json:"versionNo"`
	GenerationID string   `json:"generationId"`
	ChunkNo      int      `json:"chunkNo"`
	Title        string   `json:"title"`
	HeadingPath  []string `json:"headingPath"`
	Content      string   `json:"content"`
	PageStart    *int     `json:"pageStart"`
	PageEnd      *int     `json:"pageEnd"`
	Score        float64  `json:"score"`
}

type candidate struct {
	Payload PointPayload `json:"payload"`
	Score   float64      `json:"score"`
}

type candidateKey struct {
	workspace, document int64
	generation          string
	chunk               int
}

func (c candidate) key() candidateKey {
	p := c.Payload
	return candidateKey{p.WorkspaceID, p.DocumentID, p.GenerationID, p.ChunkNo}
}

type searchProfile struct {
	dense, sparse, rerank, trace bool
	perDocument                  int
}

type searchResult struct {
	WorkspaceID int64          `json:"workspaceId"`
	Hits        []Hit          `json:"hits"`
	Timing      timing         `json:"timingMs"`
	Diagnostics diagnostics    `json:"diagnostics"`
	Profile     map[string]any `json:"evaluationProfile,omitempty"`
}

type timing struct {
	Embedding float64 `json:"embeddingMs"`
	Qdrant    float64 `json:"qdrantMs"`
	Initial   float64 `json:"authorityInitialMs"`
	Rerank    float64 `json:"rerankMs"`
	Recheck   float64 `json:"authorityRecheckMs"`
	Total     float64 `json:"totalMs"`
	Hybrid    float64 `json:"hybridMs"`
}

type rank struct {
	DocumentCode string  `json:"documentCode"`
	GenerationID *string `json:"generationId"`
	ChunkNo      *int    `json:"chunkNo"`
	Rank         int     `json:"rank"`
	Score        float64 `json:"score"`
}

type diagnostics struct {
	Dense          []rank        `json:"qdrantCandidates"`
	Sparse         []rank        `json:"sparseCandidates"`
	Fused          []rank        `json:"fusedCandidates"`
	Authorized     []rank        `json:"authorityValidCandidates"`
	Reranked       []rank        `json:"rerankedCandidates"`
	RerankedChunks []rank        `json:"rerankedChunks"`
	Final          []rank        `json:"finalCandidates"`
	DenseFailure   *denseFailure `json:"denseFailure,omitempty"`
}

type denseFailure struct {
	Stage  string `json:"stage"`
	Reason string `json:"reason"`
}

func (s *RetrievalService) queryEmbedding(ctx context.Context, cfg EmbeddingConfig, query string) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	query = strings.TrimSpace(query)
	servingConfigIdentity := strconv.FormatInt(cfg.ID, 10) + ":" + cfg.Hash()
	done := s.embeddings.DoChan(servingConfigIdentity+"\x00"+query, func() (any, error) {
		upstream, cancel := context.WithTimeout(context.Background(), queryEmbeddingTimeout)
		defer cancel()
		vectors, err := s.index.embed(upstream, cfg, []string{query})
		if err != nil {
			return nil, err
		}
		return vectors[0], nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.([]float32), nil
	}
}

func (s *RetrievalService) search(ctx context.Context, userID, workspaceID int64, query string, options SearchOptions, profile searchProfile) (out searchResult, err error) {
	start := time.Now()
	out = searchResult{WorkspaceID: workspaceID, Hits: []Hit{}}
	query = strings.TrimSpace(query)
	if options.CandidateLimit == 0 {
		options.CandidateLimit = 30
	}
	if options.TopK == 0 {
		options.TopK = 6
	}
	if query == "" || workspaceID <= 0 || userID <= 0 || options.CandidateLimit < 1 || options.CandidateLimit > 100 || options.TopK < 1 || options.TopK > 20 {
		return out, ErrRetrievalInput
	}
	cfg, _, err := s.authority.state(ctx, workspaceID, userID, documentFilter{})
	if err != nil {
		return out, err
	}
	out.Timing.Initial = elapsed(start)

	var dense, sparse []candidate
	var denseErr error
	var stage string
	var recalled chan struct{}
	if profile.dense {
		recallCtx, cancel := context.WithTimeout(ctx, denseRecallTimeout)
		recalled = make(chan struct{})
		go func() {
			defer close(recalled)
			defer cancel()
			begin := time.Now()
			vector, err := s.queryEmbedding(recallCtx, cfg, query)
			out.Timing.Embedding = elapsed(begin)
			if err != nil {
				stage, denseErr = "embedding", err
				return
			}
			begin = time.Now()
			dense, denseErr = s.dense.Search(recallCtx, cfg.Collection, workspaceID, vector, options.CandidateLimit)
			out.Timing.Qdrant = elapsed(begin)
			stage = "qdrant"
		}()
	}
	if profile.sparse {
		begin := time.Now()
		sparse = s.sparse.search(workspaceID, cfg.ID, query, options.CandidateLimit)
		out.Timing.Hybrid = elapsed(begin)
	}
	if recalled != nil {
		<-recalled
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if denseErr != nil {
		if !profile.sparse || len(sparse) == 0 {
			return out, denseErr
		}
		dense = nil
		defer func() {
			result := "empty"
			switch {
			case err != nil:
				result = "error"
			case len(out.Hits) > 0:
				result = "hits"
			}
			s.index.metrics.recordFallback(stage, result)
		}()
		if profile.trace {
			out.Diagnostics.DenseFailure = &denseFailure{Stage: stage, Reason: denseErr.Error()}
		}
	}

	fused := dense
	if !profile.dense {
		fused = sparse
	} else if len(sparse) != 0 {
		begin := time.Now()
		fused = fuse(dense, sparse, options.CandidateLimit)
		out.Timing.Hybrid += elapsed(begin)
	}
	begin := time.Now()
	check := fused
	if profile.trace {
		check = slices.Concat(fused, dense, sparse)
	}
	current, documents, err := s.authority.state(ctx, workspaceID, userID, byCandidates(check))
	if err != nil {
		return out, err
	}
	authorized := []authorizedHit{}
	if current == cfg {
		authorized = authorize(workspaceID, cfg.ID, fused, documents)
	}
	out.Timing.Initial += elapsed(begin)
	if profile.trace {
		out.Diagnostics = diagnostics{
			Dense: candidateRanks(workspaceID, dense, documents), Sparse: candidateRanks(workspaceID, sparse, documents),
			Fused: candidateRanks(workspaceID, fused, documents), Authorized: hitRanks(authorized),
			Reranked: []rank{}, RerankedChunks: []rank{}, Final: []rank{},
			DenseFailure: out.Diagnostics.DenseFailure,
		}
	}

	begin = time.Now()
	ranked := authorized
	if profile.rerank && len(authorized) > 1 && s.rerankEnabled() {
		var scores []float64
		ranked, scores, err = s.rerank(ctx, query, authorized, false, s.rerankWeight)
		if err != nil {
			slog.Warn("retrieval rerank failed", "error", err)
			ranked = authorized
		} else if profile.trace {
			seen := map[int64]bool{}
			for i, hit := range ranked {
				row := hitRank(hit, i)
				row.Score = scores[i]
				out.Diagnostics.RerankedChunks = append(out.Diagnostics.RerankedChunks, row)
				if !seen[hit.DocumentID] {
					seen[hit.DocumentID] = true
					row.GenerationID, row.ChunkNo = nil, nil
					out.Diagnostics.Reranked = append(out.Diagnostics.Reranked, row)
				}
			}
		}
	}
	out.Timing.Rerank = elapsed(begin)

	selected := make([]candidate, 0, options.TopK)
	counts := map[int64]int{}
	versionIDs := map[candidateKey]int64{}
	for _, hit := range ranked {
		if profile.perDocument > 0 && counts[hit.DocumentID] >= profile.perDocument {
			continue
		}
		counts[hit.DocumentID]++
		selected = append(selected, hit.candidate)
		versionIDs[hit.candidate.key()] = hit.VersionID
		if len(selected) == options.TopK {
			break
		}
	}
	begin = time.Now()
	current, documents, err = s.authority.state(ctx, workspaceID, userID, byCandidates(selected))
	if err != nil && !errors.Is(err, ErrRetrievalForbidden) {
		return out, err
	}
	if err == nil && current == cfg {
		final := []authorizedHit{}
		for _, hit := range authorize(workspaceID, cfg.ID, selected, documents) {
			if hit.VersionID == versionIDs[hit.candidate.key()] {
				out.Hits = append(out.Hits, hit.Hit)
				final = append(final, hit)
			}
		}
		if profile.trace {
			out.Diagnostics.Final = hitRanks(final)
		}
	}
	out.Timing.Recheck = elapsed(begin)
	out.Timing.Total = elapsed(start)
	return out, nil
}

type authorizedHit struct {
	Hit
	candidate candidate
}

func authorize(workspaceID, configID int64, candidates []candidate, documents map[int64]documentState) []authorizedHit {
	hits := make([]authorizedHit, 0, len(candidates))
	seen := map[candidateKey]bool{}
	for _, c := range candidates {
		p := c.Payload
		d, ok := documents[p.DocumentID]
		if !ok || !d.ready(configID) || p.WorkspaceID != workspaceID || p.VersionNo != d.versionNo.Int64 ||
			p.Revision != d.revision || p.GenerationID != d.generation.String || p.ChunkNo < 0 ||
			(p.EmbeddingConfigID != 0 && p.EmbeddingConfigID != configID) ||
			strings.TrimSpace(p.Body) == "" || !finite(c.Score) || seen[c.key()] {
			continue
		}
		seen[c.key()] = true
		headings := p.HeadingPath
		if headings == nil {
			headings = []string{}
		}
		hits = append(hits, authorizedHit{Hit: Hit{
			DocumentID: d.id, DocumentCode: d.code, VersionID: d.versionID.Int64, VersionNo: p.VersionNo,
			GenerationID: p.GenerationID, ChunkNo: p.ChunkNo, Title: d.title, HeadingPath: headings,
			Content: p.Body, PageStart: p.PageStart, PageEnd: p.PageEnd, Score: c.Score,
		}, candidate: c})
	}
	return hits
}

func fuse(dense, sparse []candidate, limit int) []candidate {
	type entry struct {
		candidate
		dense, sparse int
	}
	positions := map[candidateKey]int{}
	var entries []entry
	for route, candidates := range [][]candidate{dense, sparse} {
		for i, c := range candidates {
			key := c.key()
			position, found := positions[key]
			if !found {
				position = len(entries)
				positions[key] = position
				c.Score = 0
				entries = append(entries, entry{c, math.MaxInt, math.MaxInt})
			}
			e := &entries[position]
			r := &e.dense
			if route == 1 {
				r = &e.sparse
			}
			if *r != math.MaxInt {
				continue
			}
			*r = i + 1
			e.Score += 1 / float64(60+*r)
		}
	}
	slices.SortFunc(entries, func(a, b entry) int {
		if score := cmp.Compare(b.Score, a.Score); score != 0 {
			return score
		}
		if denseRank := cmp.Compare(a.dense, b.dense); denseRank != 0 {
			return denseRank
		}
		return cmp.Compare(a.sparse, b.sparse)
	})
	result := make([]candidate, 0, min(limit, len(entries)))
	for _, e := range entries[:min(limit, len(entries))] {
		result = append(result, e.candidate)
	}
	return result
}

func candidateRanks(workspaceID int64, candidates []candidate, documents map[int64]documentState) []rank {
	result := []rank{}
	for i, c := range candidates {
		d, ok := documents[c.Payload.DocumentID]
		if ok && c.Payload.WorkspaceID == workspaceID && finite(c.Score) {
			result = append(result, rank{d.code, &c.Payload.GenerationID, &c.Payload.ChunkNo, i + 1, c.Score})
		}
	}
	return result
}

func hitRank(hit authorizedHit, i int) rank {
	return rank{hit.DocumentCode, &hit.GenerationID, &hit.ChunkNo, i + 1, hit.Score}
}

func hitRanks(hits []authorizedHit) []rank {
	result := make([]rank, 0, len(hits))
	for i, hit := range hits {
		result = append(result, hitRank(hit, i))
	}
	return result
}

func finite(v float64) bool           { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func elapsed(start time.Time) float64 { return float64(time.Since(start)) / float64(time.Millisecond) }

package rag

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
)

const evaluationPath = "/internal/v1/evaluation/retrieval"

type evaluationRequest struct {
	WorkspaceID          int64                 `json:"workspaceId"`
	Query                string                `json:"query"`
	CandidateLimit       *int                  `json:"candidateLimit"`
	TopK                 *int                  `json:"topK"`
	Variant              string                `json:"variant"`
	Mode                 string                `json:"mode"`
	MaxChunksPerDocument *int                  `json:"maxChunksPerDocument"`
	DocumentCodes        []string              `json:"documentCodes"`
	Candidates           []evaluationCandidate `json:"candidates"`
	InputVariant         string                `json:"inputVariant"`
}

type evaluationCandidate struct {
	DocumentCode string   `json:"documentCode"`
	GenerationID string   `json:"generationId"`
	ChunkNo      *int     `json:"chunkNo"`
	Rank         int      `json:"rank"`
	Score        *float64 `json:"score"`
}

func (s *RetrievalService) RegisterEvaluationRoutes(mux *http.ServeMux, token string) {
	expected := sha256.Sum256([]byte("Bearer " + token))
	for _, path := range []string{"", "/ab", "/chunks-topk", "/candidates", "/readiness", "/hybrid-status", "/chunks", "/rerank"} {
		mux.HandleFunc("POST "+evaluationPath+path, func(w http.ResponseWriter, r *http.Request) {
			actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
			if strings.TrimSpace(token) == "" || subtle.ConstantTimeCompare(expected[:], actual[:]) != 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var request evaluationRequest
			defer r.Body.Close()
			d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
			if err := d.Decode(&request); err != nil || request.WorkspaceID <= 0 || d.Decode(new(any)) != io.EOF {
				http.Error(w, ErrRetrievalInput.Error(), http.StatusBadRequest)
				return
			}
			result, err := s.evaluate(r.Context(), path, request)
			if err != nil {
				switch {
				case errors.Is(err, ErrRetrievalInput):
					http.Error(w, err.Error(), http.StatusBadRequest)
				case errors.Is(err, ErrRetrievalForbidden):
					http.Error(w, err.Error(), http.StatusForbidden)
				case errors.Is(err, ErrEvaluationNotReady):
					http.Error(w, err.Error(), http.StatusConflict)
				default:
					slog.Error("evaluation request failed", "path", path, "error", err)
					http.Error(w, "retrieval evaluation failed", http.StatusInternalServerError)
				}
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			if err := json.NewEncoder(w).Encode(result); err != nil {
				slog.Debug("write retrieval evaluation response", "error", err)
			}
		})
	}
}

func (s *RetrievalService) evaluate(ctx context.Context, path string, r evaluationRequest) (any, error) {
	switch path {
	case "/readiness", "/hybrid-status", "/chunks":
		return s.evaluateCorpus(ctx, path, r)
	case "/rerank":
		return s.evaluateRerank(ctx, r)
	}

	profile := searchProfile{dense: true, sparse: true, rerank: true, trace: true}
	options := SearchOptions{}
	if r.CandidateLimit != nil {
		options.CandidateLimit = *r.CandidateLimit
		if options.CandidateLimit == 0 {
			return nil, ErrRetrievalInput
		}
	}
	if r.TopK != nil {
		options.TopK = *r.TopK
		if options.TopK == 0 {
			return nil, ErrRetrievalInput
		}
	}

	var label string
	switch path {
	case "/ab":
		if r.Variant != "A" && r.Variant != "B" {
			return nil, ErrRetrievalInput
		}
		profile.sparse, profile.perDocument, label = r.Variant == "B", 2, r.Variant
	case "/chunks-topk":
		if options.CandidateLimit != 30 || options.TopK != 5 {
			return nil, ErrRetrievalInput
		}
		profile.perDocument, label = 5, "HYBRID_CHUNK_TOPK"
	case "/candidates":
		profile.sparse, profile.rerank = false, false
	default:
		switch r.Mode {
		case "":
		case "dense":
			profile.sparse, profile.rerank = false, false
		case "bm25":
			profile.dense, profile.rerank = false, false
		case "hybrid":
			profile.rerank = false
		case "rerank":
		default:
			return nil, ErrRetrievalInput
		}
		if r.MaxChunksPerDocument != nil {
			profile.perDocument = *r.MaxChunksPerDocument
			if profile.perDocument < 0 || profile.perDocument > 10 {
				return nil, ErrRetrievalInput
			}
		}
	}
	owner, err := s.authority.owner(ctx, r.WorkspaceID)
	if err != nil {
		return nil, err
	}
	result, err := s.search(ctx, owner, r.WorkspaceID, r.Query, options, profile)
	if label != "" {
		result.Profile = map[string]any{"variant": label, "maxChunksPerDocument": profile.perDocument}
	}
	return result, err
}

type readinessRow struct {
	DocumentCode string  `json:"documentCode"`
	DocumentID   *int64  `json:"documentId"`
	VersionID    *int64  `json:"versionId"`
	GenerationID *string `json:"generationId"`
	Ready        bool    `json:"ready"`
	Reason       string  `json:"reason"`
}

type evaluationChunk struct {
	DocumentCode string   `json:"documentCode"`
	GenerationID string   `json:"generationId"`
	ChunkNo      int      `json:"chunkNo"`
	Content      string   `json:"content"`
	HeadingPath  []string `json:"headingPath"`
	ContentHash  string   `json:"contentHash"`
}

func (s *RetrievalService) evaluateCorpus(ctx context.Context, path string, r evaluationRequest) (any, error) {
	if len(r.DocumentCodes) == 0 {
		return nil, ErrRetrievalInput
	}
	owner, err := s.authority.owner(ctx, r.WorkspaceID)
	if err != nil {
		return nil, err
	}
	filter := documentFilter{codes: r.DocumentCodes, allowUninitialized: path == "/readiness"}
	cfg, docs, err := s.authority.state(ctx, r.WorkspaceID, owner, filter)
	if err != nil {
		return nil, err
	}
	if path == "/hybrid-status" {
		status := s.sparse.status(r.WorkspaceID, cfg.ID)
		status["rerankEnabled"], status["rerankWeight"] = s.rerankEnabled(), s.rerankWeight
		status["maxChunksPerDocument"], status["documentLimitPolicy"] = 0, "NONE"
		return status, nil
	}
	byCode := documentsByCode(docs)
	if path == "/readiness" {
		rows := make([]readinessRow, 0, len(r.DocumentCodes))
		for _, code := range r.DocumentCodes {
			rows = append(rows, documentReadiness(code, byCode, cfg.ID))
		}
		return map[string]any{"workspaceId": r.WorkspaceID, "documents": rows}, nil
	}

	result := []evaluationChunk{}
	for _, code := range r.DocumentCodes {
		doc, ok := byCode[code]
		if !ok || !doc.ready(cfg.ID) {
			return nil, ErrEvaluationNotReady
		}
		chunks, err := s.readGeneration(ctx, doc)
		if err != nil {
			return nil, err
		}
		for _, chunk := range chunks {
			headings := chunk.HeadingPath
			if headings == nil {
				headings = []string{}
			}
			result = append(result, evaluationChunk{code, doc.generation.String, chunk.ChunkNo, chunk.Text, headings, chunk.ContentHash})
		}
	}
	if err := s.recheckCorpus(ctx, r.WorkspaceID, owner, cfg, filter, docs); err != nil {
		return nil, err
	}
	return map[string]any{"workspaceId": r.WorkspaceID, "chunks": result}, nil
}

func documentsByCode(docs map[int64]documentState) map[string]documentState {
	byCode := make(map[string]documentState, len(docs))
	for _, d := range docs {
		byCode[d.code] = d
	}
	return byCode
}

func documentReadiness(code string, docs map[string]documentState, configID int64) readinessRow {
	result := readinessRow{DocumentCode: code, Reason: "DOCUMENT_NOT_FOUND"}
	if strings.TrimSpace(code) == "" {
		result.Reason = "DOCUMENT_CODE_INVALID"
		return result
	}
	d, ok := docs[code]
	if !ok {
		return result
	}
	result.DocumentID = &d.id
	result.Reason = d.reason(configID)
	result.Ready = d.ready(configID)
	if d.status == 2 && d.versionNo.Valid {
		if d.versionID.Valid {
			result.VersionID = &d.versionID.Int64
		}
		if d.generation.Valid && d.generation.String != "" {
			result.GenerationID = &d.generation.String
		}
	}
	return result
}

func (s *RetrievalService) recheckCorpus(ctx context.Context, workspaceID, owner int64, cfg EmbeddingConfig, filter documentFilter, previous map[int64]documentState) error {
	current, docs, err := s.authority.state(ctx, workspaceID, owner, filter)
	if err != nil {
		return err
	}
	if current != cfg {
		return ErrEvaluationNotReady
	}
	for id, old := range previous {
		if doc, ok := docs[id]; !ok || !doc.ready(cfg.ID) || doc.generation != old.generation || doc.versionID != old.versionID ||
			doc.versionNo != old.versionNo || doc.revision != old.revision {
			return ErrEvaluationNotReady
		}
	}
	return nil
}

func (s *RetrievalService) evaluateRerank(ctx context.Context, r evaluationRequest) (any, error) {
	query := strings.TrimSpace(r.Query)
	topK := 5
	if r.TopK != nil {
		topK = *r.TopK
	}
	variant := strings.TrimSpace(r.InputVariant)
	if variant == "" {
		variant = "STRUCTURAL_CONTEXT"
	}
	if query == "" || topK < 1 || topK > 100 || len(r.Candidates) < 2 || len(r.Candidates) > 100 ||
		(variant != "RAW_CHUNK" && variant != "STRUCTURAL_CONTEXT") {
		return nil, ErrRetrievalInput
	}

	type replayKey struct {
		code, generation string
		chunk            int
	}
	keys := map[replayKey]bool{}
	seenCodes := map[string]bool{}
	filter := documentFilter{}
	for _, c := range r.Candidates {
		if strings.TrimSpace(c.DocumentCode) == "" || strings.TrimSpace(c.GenerationID) == "" ||
			c.ChunkNo == nil || *c.ChunkNo < 0 || c.Rank < 1 || c.Score == nil || !finite(*c.Score) {
			return nil, ErrRetrievalInput
		}
		key := replayKey{c.DocumentCode, c.GenerationID, *c.ChunkNo}
		if keys[key] {
			return nil, ErrRetrievalInput
		}
		keys[key] = true
		if !seenCodes[c.DocumentCode] {
			seenCodes[c.DocumentCode] = true
			filter.codes = append(filter.codes, c.DocumentCode)
		}
	}
	if !s.rerankEnabled() {
		return nil, ErrEvaluationNotReady
	}
	owner, err := s.authority.owner(ctx, r.WorkspaceID)
	if err != nil {
		return nil, err
	}
	cfg, docs, err := s.authority.state(ctx, r.WorkspaceID, owner, filter)
	if err != nil {
		return nil, err
	}
	byCode := documentsByCode(docs)
	candidates := map[replayKey]candidate{}
	for _, code := range filter.codes {
		d, ok := byCode[code]
		if !ok || !d.ready(cfg.ID) {
			return nil, ErrEvaluationNotReady
		}
		chunks, err := s.readGeneration(ctx, d)
		if err != nil {
			return nil, err
		}
		for _, chunk := range chunks {
			key := replayKey{code, d.generation.String, chunk.ChunkNo}
			if keys[key] {
				candidates[key] = d.candidate(chunk)
			}
		}
	}
	slices.SortStableFunc(r.Candidates, func(a, b evaluationCandidate) int {
		if v := cmp.Compare(a.Rank, b.Rank); v != 0 {
			return v
		}
		if v := cmp.Compare(a.DocumentCode, b.DocumentCode); v != 0 {
			return v
		}
		return cmp.Compare(*a.ChunkNo, *b.ChunkNo)
	})
	ordered := make([]candidate, 0, len(r.Candidates))
	for _, c := range r.Candidates {
		item, ok := candidates[replayKey{c.DocumentCode, c.GenerationID, *c.ChunkNo}]
		if !ok {
			return nil, ErrRetrievalInput
		}
		item.Score = *c.Score
		ordered = append(ordered, item)
	}
	hits := authorize(r.WorkspaceID, cfg.ID, ordered, docs)
	if len(hits) != len(ordered) {
		return nil, ErrEvaluationNotReady
	}
	if err := s.recheckCorpus(ctx, r.WorkspaceID, owner, cfg, filter, docs); err != nil {
		return nil, err
	}
	ranked, scores, err := s.rerank(ctx, query, hits, variant == "RAW_CHUNK", 1)
	if err != nil {
		return nil, err
	}
	if err := s.recheckCorpus(ctx, r.WorkspaceID, owner, cfg, filter, docs); err != nil {
		return nil, err
	}
	rows := make([]rank, 0, min(topK, len(ranked)))
	for i, hit := range ranked[:min(topK, len(ranked))] {
		row := hitRank(hit, i)
		row.Score = scores[i]
		rows = append(rows, row)
	}
	return map[string]any{"workspaceId": r.WorkspaceID, "rerankApplied": true, "inputVariant": variant, "candidates": rows}, nil
}

package rag

import (
	"context"
	"errors"
	"net/http"
)

func (q Qdrant) Search(ctx context.Context, collection string, workspaceID int64, vector []float32, limit int) ([]candidate, error) {
	var response struct {
		Result []struct {
			Score   *float64 `json:"score"`
			Payload struct {
				PointPayload
				ChunkNo  *int   `json:"chunk_no"`
				Revision *int64 `json:"index_input_revision"`
			} `json:"payload"`
		} `json:"result"`
	}
	body := map[string]any{
		"vector": vector, "limit": limit, "with_payload": true, "with_vector": false,
		"filter": map[string]any{"must": []any{map[string]any{"key": "workspace_id", "match": map[string]int64{"value": workspaceID}}}},
	}
	if _, err := q.request(ctx, http.MethodPost, q.collection(collection)+"/points/search", body, &response); err != nil {
		return nil, err
	}
	if response.Result == nil {
		return nil, errors.New("missing Qdrant search result")
	}
	candidates := make([]candidate, 0, min(limit, len(response.Result)))
	for _, row := range response.Result[:min(limit, len(response.Result))] {
		p := row.Payload.PointPayload
		if p.WorkspaceID != workspaceID || p.DocumentID <= 0 || p.VersionNo <= 0 || p.GenerationID == "" ||
			row.Payload.ChunkNo == nil || row.Payload.Revision == nil || row.Score == nil || !finite(*row.Score) {
			continue
		}
		p.ChunkNo, p.Revision = *row.Payload.ChunkNo, *row.Payload.Revision
		candidates = append(candidates, candidate{Payload: p, Score: *row.Score})
	}
	return candidates, nil
}

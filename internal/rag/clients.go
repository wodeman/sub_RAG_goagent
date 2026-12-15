package rag

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

type EmbeddingConfig struct {
	ID                                    int64
	Provider, Model, Distance, Collection string
	Dimension                             int
}

func DefaultEmbeddingConfig() EmbeddingConfig {
	return EmbeddingConfig{Provider: "DashScope", Model: "text-embedding-v4", Dimension: 1024, Distance: "COSINE", Collection: "hex_workspace_rag_v1"}
}

func SiliconFlowEmbeddingConfig() EmbeddingConfig {
	return EmbeddingConfig{Provider: "SiliconFlow", Model: "BAAI/bge-m3", Dimension: 1024, Distance: "COSINE", Collection: "hex_workspace_rag_bge_m3"}
}

func (c EmbeddingConfig) Hash() string {
	return checksum(fmt.Appendf(nil, "%s|%s|%d|%s|%s", c.Provider, c.Model, c.Dimension, c.Distance, c.Collection))
}

type Embedder interface {
	Embed(context.Context, EmbeddingConfig, []string) ([][]float32, error)
}

type DashScope struct {
	URL, APIKey string
	Client      *http.Client
}

func (d DashScope) Embed(ctx context.Context, cfg EmbeddingConfig, texts []string) ([][]float32, error) {
	endpoint := d.URL
	if endpoint == "" {
		endpoint = "https://dashscope.aliyuncs.com/compatible-mode/v1/embeddings"
	}
	if cfg.Provider != "" && cfg.Provider != "DashScope" {
		return nil, errors.New("DashScope cannot embed into a different provider's vector space")
	}
	body := map[string]any{"model": cfg.Model, "input": texts, "dimensions": cfg.Dimension}
	return openAIEmbeddings(ctx, d.Client, "DashScope", endpoint, d.APIKey, body, len(texts), cfg.Dimension)
}

type SiliconFlow struct {
	APIKey string
	URL    string
	Client *http.Client
}

func (s SiliconFlow) Embed(ctx context.Context, cfg EmbeddingConfig, texts []string) ([][]float32, error) {
	if cfg.Provider != "SiliconFlow" {
		return nil, errors.New("SiliconFlow cannot embed into a different provider's vector space")
	}
	if s.URL == "" {
		s.URL = "https://api.siliconflow.cn/v1/embeddings"
	}
	body := map[string]any{"model": cfg.Model, "input": texts}
	return openAIEmbeddings(ctx, s.Client, "SiliconFlow", s.URL, s.APIKey, body, len(texts), cfg.Dimension)
}

func openAIEmbeddings(ctx context.Context, client *http.Client, provider, endpoint, key string, body any, count, dimension int) ([][]float32, error) {
	if key == "" {
		return nil, fmt.Errorf("%s API key is missing", provider)
	}
	var response struct {
		Data []struct {
			Index  *int       `json:"index"`
			Vector []*float32 `json:"embedding"`
		} `json:"data"`
	}
	if _, err := requestJSON(ctx, client, http.MethodPost, endpoint, "Authorization", "Bearer "+key, body, &response); err != nil {
		return nil, fmt.Errorf("%s embeddings: %w", provider, err)
	}
	vectors := make([][]float32, count)
	for _, item := range response.Data {
		if item.Index == nil || *item.Index < 0 || *item.Index >= len(vectors) || vectors[*item.Index] != nil || item.Vector == nil {
			return nil, fmt.Errorf("invalid %s embedding index or vector", provider)
		}
		vector := make([]float32, len(item.Vector))
		for i, value := range item.Vector {
			if value == nil {
				return nil, fmt.Errorf("null %s embedding coordinate", provider)
			}
			vector[i] = *value
		}
		vectors[*item.Index] = vector
	}
	return vectors, validateVectors(vectors, count, dimension)
}

func validateVectors(vectors [][]float32, count, dimension int) error {
	if len(vectors) != count {
		return errors.New("embedding count mismatch")
	}
	for _, vector := range vectors {
		if len(vector) != dimension {
			return errors.New("embedding dimension mismatch")
		}
		for _, value := range vector {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return errors.New("non-finite embedding")
			}
		}
	}
	return nil
}

type VectorPoint struct {
	ID      string       `json:"id"`
	Vector  []float32    `json:"vector"`
	Payload PointPayload `json:"payload"`
}

type PointPayload struct {
	WorkspaceID       int64    `json:"workspace_id"`
	DocumentID        int64    `json:"document_id"`
	VersionNo         int64    `json:"version_no"`
	Revision          int64    `json:"index_input_revision"`
	GenerationID      string   `json:"generation_id"`
	ChunkNo           int      `json:"chunk_no"`
	DocumentCode      string   `json:"document_code"`
	HeadingPath       []string `json:"heading_path"`
	Body              string   `json:"body"`
	PageStart         *int     `json:"page_start"`
	PageEnd           *int     `json:"page_end"`
	ContentHash       string   `json:"content_hash"`
	EmbeddingConfigID int64    `json:"embedding_config_id"`
}

// PointID matches Java's UUID.nameUUIDFromBytes, which hashes the name alone.
func PointID(generation string, chunkNo int) string {
	id := uuid.UUID(md5.Sum(fmt.Appendf(nil, "%s:%d", generation, chunkNo)))
	id[6] = (id[6] & 0x0f) | 0x30
	id[8] = (id[8] & 0x3f) | 0x80
	return id.String()
}

type VectorStore interface {
	Ensure(context.Context, EmbeddingConfig) error
	Upsert(context.Context, string, []VectorPoint) error
	Verify(context.Context, string, string, []string) error
	Delete(context.Context, string, string) error
}

type Qdrant struct {
	URL, APIKey string
	Client      *http.Client
}

func (q Qdrant) collection(collection string) string {
	base := q.URL
	if base == "" {
		base = "http://127.0.0.1:6333"
	}
	return strings.TrimRight(base, "/") + "/collections/" + url.PathEscape(collection)
}

func (q Qdrant) request(ctx context.Context, method, endpoint string, body, result any) (int, error) {
	return requestJSON(ctx, q.Client, method, endpoint, "api-key", q.APIKey, body, result)
}

func (q Qdrant) Ensure(ctx context.Context, cfg EmbeddingConfig) error {
	endpoint := q.collection(cfg.Collection)
	var info struct {
		Result struct {
			Config struct {
				Params struct {
					Vectors struct {
						Size     int
						Distance string
					}
				}
			}
		}
	}
	status, err := q.request(ctx, http.MethodGet, endpoint, nil, &info)
	if status == http.StatusNotFound {
		distances := map[string]string{"COSINE": "Cosine", "DOT": "Dot", "EUCLID": "Euclid", "MANHATTAN": "Manhattan"}
		distance, ok := distances[strings.ToUpper(cfg.Distance)]
		if !ok {
			return fmt.Errorf("unsupported Qdrant distance %q", cfg.Distance)
		}
		body := map[string]any{"vectors": map[string]any{"size": cfg.Dimension, "distance": distance}}
		if _, err := q.request(ctx, http.MethodPut, endpoint, body, nil); err != nil {
			// Another writer may have created the collection after our GET.
			if _, readErr := q.request(ctx, http.MethodGet, endpoint, nil, &info); readErr != nil {
				return err
			}
		} else if _, err := q.request(ctx, http.MethodGet, endpoint, nil, &info); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	vectors := info.Result.Config.Params.Vectors
	if vectors.Size != cfg.Dimension || !strings.EqualFold(vectors.Distance, cfg.Distance) {
		return errors.New("Qdrant collection vector space mismatch")
	}
	return nil
}

func (q Qdrant) Upsert(ctx context.Context, collection string, points []VectorPoint) error {
	_, err := q.request(ctx, http.MethodPut, q.collection(collection)+"/points?wait=true", map[string]any{"points": points}, nil)
	return err
}

func generationFilter(generation string) map[string]any {
	return map[string]any{"must": []any{map[string]any{"key": "generation_id", "match": map[string]string{"value": generation}}}}
}

func (q Qdrant) count(ctx context.Context, collection, generation string) (int, error) {
	var reply struct{ Result struct{ Count *int } }
	_, err := q.request(ctx, http.MethodPost, q.collection(collection)+"/points/count",
		map[string]any{"filter": generationFilter(generation), "exact": true}, &reply)
	if err != nil {
		return 0, err
	}
	if reply.Result.Count == nil {
		return 0, errors.New("missing Qdrant point count")
	}
	return *reply.Result.Count, nil
}

const pointBatch = 64

func (q Qdrant) Verify(ctx context.Context, collection, generation string, expected []string) error {
	count, err := q.count(ctx, collection, generation)
	if err != nil {
		return err
	}
	if count != len(expected) {
		return fmt.Errorf("Qdrant count %d, expected %d", count, len(expected))
	}
	seen := make(map[string]bool, len(expected))
	for start := 0; start < len(expected); start += pointBatch {
		ids := expected[start:min(start+pointBatch, len(expected))]
		pending := make(map[string]bool, len(ids))
		for _, id := range ids {
			if seen[id] {
				return errors.New("duplicate expected Qdrant ID")
			}
			seen[id] = true
			pending[id] = true
		}
		var reply struct {
			Result []struct {
				ID      string
				Payload PointPayload
			}
		}
		if _, err := q.request(ctx, http.MethodPost, q.collection(collection)+"/points",
			map[string]any{"ids": ids, "with_payload": []string{"generation_id"}, "with_vector": false}, &reply); err != nil {
			return err
		}
		for _, point := range reply.Result {
			if !pending[point.ID] || point.Payload.GenerationID != generation {
				return errors.New("unexpected Qdrant point identity")
			}
			delete(pending, point.ID)
		}
		if len(pending) != 0 {
			return errors.New("Qdrant generation is missing point IDs")
		}
	}
	return nil
}

func (q Qdrant) Delete(ctx context.Context, collection, generation string) error {
	endpoint := q.collection(collection)
	status, err := q.request(ctx, http.MethodPost, endpoint+"/points/delete?wait=true",
		map[string]any{"filter": generationFilter(generation)}, nil)
	if status == http.StatusNotFound {
		status, err = q.request(ctx, http.MethodGet, endpoint, nil, nil)
		if status == http.StatusNotFound {
			return nil
		}
		if err == nil {
			return errors.New("Qdrant deletion endpoint returned 404 for existing collection")
		}
	}
	if err != nil {
		return err
	}
	count, err := q.count(ctx, collection, generation)
	if err == nil && count != 0 {
		return errors.New("Qdrant generation still contains points")
	}
	return err
}

func requestJSON(ctx context.Context, client *http.Client, method, endpoint, header, key string, body, result any) (int, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set(header, key)
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("%s %s returned HTTP %d", method, req.URL.Path, resp.StatusCode)
	}
	if result == nil {
		_, err = io.Copy(io.Discard, resp.Body)
	} else {
		err = json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(result)
	}
	return resp.StatusCode, err
}

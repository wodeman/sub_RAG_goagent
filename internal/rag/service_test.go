package rag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestPublishCASCommitsOrRollsBack(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		genStatus, genJob, liveRevision, configID int
		genToken                                  string
		cas                                       int64
		want                                      error
	}{
		{"publish", 1, 51, 8, 12, "owner", 1, nil},
		{"lease CAS rolls back pointer", 1, 51, 8, 12, "owner", 0, errLeaseLost},
		{"stale document revision", 1, 51, 9, 12, "owner", 0, errStaleInput},
		{"changed serving vector space", 1, 51, 8, 13, "owner", 0, errors.New("serving embedding config changed")},
		{"building generation", 0, 51, 8, 12, "owner", 0, errors.New("generation is not ready or job identity does not match")},
		{"different job", 1, 52, 8, 12, "owner", 0, errors.New("generation is not ready or job identity does not match")},
		{"different generation owner", 1, 51, 8, 12, "other", 0, errors.New("generation is not ready or job identity does not match")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mock := mockService(t)
			mock.ExpectBegin()
			mock.ExpectQuery("FROM knowledge_index_generation WHERE generation_id=.*FOR UPDATE").
				WithArgs("gen").WillReturnRows(sqlmock.NewRows([]string{"status", "job", "workspace", "doc", "version", "revision", "config", "token"}).
				AddRow(tc.genStatus, tc.genJob, 10, 20, 4, 8, 12, tc.genToken))
			validGeneration := tc.genStatus == 1 && tc.genJob == 51 && tc.genToken == "owner"
			if validGeneration {
				mock.ExpectQuery("FROM document WHERE id=.*FOR UPDATE").WithArgs(20).
					WillReturnRows(sqlmock.NewRows([]string{"workspace", "version", "revision"}).AddRow(10, 4, tc.liveRevision))
				if tc.liveRevision == 8 {
					mock.ExpectQuery("FROM knowledge_serving_vector_space WHERE id=1 FOR SHARE").
						WillReturnRows(sqlmock.NewRows([]string{"config"}).AddRow(tc.configID))
					if tc.configID == 12 {
						mock.ExpectQuery("SELECT id FROM knowledge_index_job WHERE id=.*FOR UPDATE").WithArgs(51).
							WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(51))
						mock.ExpectExec("INSERT INTO knowledge_index_state").WithArgs(20, "gen", "gen").
							WillReturnResult(sqlmock.NewResult(0, 1))
						mock.ExpectExec("UPDATE knowledge_index_job SET status=2.*"+regexp.QuoteMeta(liveJob)).
							WithArgs(51, "job", 10, 20, 4, 8, "owner").WillReturnResult(sqlmock.NewResult(0, tc.cas))
					}
				}
			}
			if tc.want == nil {
				mock.ExpectCommit()
			} else {
				mock.ExpectRollback()
			}
			err := s.publish(t.Context(), job{ID: 51, Workspace: 10, Document: 20, Version: 4, Revision: 8, Code: "job", Token: "owner"}, "gen")
			if (err == nil) != (tc.want == nil) || (tc.want != nil && err.Error() != tc.want.Error()) {
				t.Fatalf("publication returned %v", err)
			}
		})
	}
}

type objectMemory struct {
	data     map[string][]byte
	readKeys []string
	removed  []string
}

func (o *objectMemory) Open(ctx context.Context, bucket, key string) (io.ReadCloser, error) {
	o.readKeys = append(o.readKeys, bucket+"/"+key)
	b, ok := o.data[bucket+"/"+key]
	if !ok {
		return nil, errors.New("missing object")
	}
	return io.NopCloser(bytes.NewReader(b)), ctx.Err()
}
func (o *objectMemory) Put(ctx context.Context, bucket, key, typ string, r io.Reader, n int64) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if n != int64(len(b)) || typ != "application/json" {
		return errors.New("invalid object upload")
	}
	o.data[bucket+"/"+key] = b
	return ctx.Err()
}
func (o *objectMemory) Remove(ctx context.Context, bucket, key string) error {
	o.removed = append(o.removed, bucket+"/"+key)
	delete(o.data, bucket+"/"+key)
	return ctx.Err()
}

type vectorMemory struct {
	config   EmbeddingConfig
	points   []VectorPoint
	verified []string
	deleted  []string
}

func (v *vectorMemory) Ensure(ctx context.Context, cfg EmbeddingConfig) error {
	v.config = cfg
	return ctx.Err()
}
func (v *vectorMemory) Upsert(ctx context.Context, _ string, points []VectorPoint) error {
	v.points = append(v.points, points...)
	return ctx.Err()
}
func (v *vectorMemory) Verify(ctx context.Context, _, gen string, ids []string) error {
	for i, id := range ids {
		if i >= len(v.points) || v.points[i].ID != id || v.points[i].Payload.GenerationID != gen {
			return errors.New("vectors do not match")
		}
	}
	v.verified = append(v.verified, ids...)
	return ctx.Err()
}
func (v *vectorMemory) Delete(ctx context.Context, collection, generation string) error {
	v.deleted = append(v.deleted, collection+"/"+generation)
	return ctx.Err()
}

type embedFunc func(context.Context, EmbeddingConfig, []string) ([][]float32, error)

func (f embedFunc) Embed(ctx context.Context, cfg EmbeddingConfig, texts []string) ([][]float32, error) {
	return f(ctx, cfg, texts)
}

func TestBuildCreatesVerifiedGenerationAndReusesParse(t *testing.T) {
	s, mock := mockService(t)
	sourceBody := []byte("# Heading\n\nBody")
	sourceHash := checksum(sourceBody)
	parseKey := "knowledge/parsed/20/4/" + parserVersion + "/" + sourceHash + ".json"
	objects := &objectMemory{data: map[string][]byte{"source/v4": sourceBody}}
	s.Objects = objects
	vectors := &vectorMemory{}
	s.Vectors = vectors
	s.Config.Dimension = 2
	s.Embedder = embedFunc(func(ctx context.Context, cfg EmbeddingConfig, texts []string) ([][]float32, error) {
		if cfg.ID != 12 || len(texts) != 1 || texts[0] != "标题：Title\n路径：Heading\n正文：Body" {
			t.Fatalf("embedding input %+v / %q", cfg, texts)
		}
		return [][]float32{{1, 2}}, ctx.Err()
	})
	j := job{ID: 51, Workspace: 10, Document: 20, Version: 4, Revision: 8, Code: "job", Token: "owner"}
	mock.ExpectQuery("FROM document d JOIN document_version").WithArgs(20, 10, 4, 8).
		WillReturnRows(sqlmock.NewRows([]string{"name", "title", "code", "bucket", "path", "type", "hash"}).
			AddRow("note.md", "Title", "doc", "source", "v4", "text/markdown", sourceHash))
	mock.ExpectQuery("FROM knowledge_parse_artifact").WithArgs(20, 4, sourceHash, parserVersion, parseSchema).
		WillReturnRows(sqlmock.NewRows([]string{"key", "digest"}))
	mock.ExpectExec("INSERT INTO knowledge_parse_artifact").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO knowledge_embedding_config").
		WithArgs(s.Config.Hash(), s.Config.Provider, s.Config.Model, 2, s.Config.Distance, s.Config.Collection).
		WillReturnResult(sqlmock.NewResult(12, 1))
	mock.ExpectExec("INSERT INTO knowledge_serving_vector_space").WithArgs(s.Config.Hash()).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery("FROM knowledge_serving_vector_space s JOIN knowledge_embedding_config").
		WillReturnRows(sqlmock.NewRows([]string{"id", "provider", "model", "dimension", "distance", "collection", "hash"}).
			AddRow(12, s.Config.Provider, s.Config.Model, 2, s.Config.Distance, s.Config.Collection, s.Config.Hash()))

	mock.ExpectExec("INSERT INTO knowledge_index_generation").
		WithArgs("gen", 12, chunkConfig, chunkKey("gen"), 51, "owner").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("SET g.chunk_artifact_checksum=.*g.chunk_count=").WithArgs(sqlmock.AnyArg(), 1, "gen", "owner").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("SET g.status=1").WithArgs("gen", "owner").WillReturnResult(sqlmock.NewResult(0, 1))

	mock.ExpectBegin()
	mock.ExpectQuery("FROM knowledge_index_generation WHERE generation_id=.*FOR UPDATE").WithArgs("gen").
		WillReturnRows(sqlmock.NewRows([]string{"status", "job", "workspace", "doc", "version", "revision", "config", "token"}).
			AddRow(1, 51, 10, 20, 4, 8, 12, "owner"))
	mock.ExpectQuery("FROM document WHERE id=.*FOR UPDATE").WithArgs(20).
		WillReturnRows(sqlmock.NewRows([]string{"workspace", "version", "revision"}).AddRow(10, 4, 8))
	mock.ExpectQuery("FROM knowledge_serving_vector_space WHERE id=1 FOR SHARE").
		WillReturnRows(sqlmock.NewRows([]string{"config"}).AddRow(12))
	mock.ExpectQuery("SELECT id FROM knowledge_index_job WHERE id=.*FOR UPDATE").WithArgs(51).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(51))
	mock.ExpectExec("INSERT INTO knowledge_index_state").WithArgs(20, "gen", "gen").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE knowledge_index_job SET status=2").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if err := s.build(t.Context(), j, "gen"); err != nil {
		t.Fatal(err)
	}
	if len(vectors.verified) != 1 || vectors.verified[0] != PointID("gen", 0) || vectors.points[0].Payload.Revision != 8 ||
		vectors.points[0].Payload.EmbeddingConfigID != 12 {
		t.Fatalf("wrong materialized points: %+v", vectors)
	}
	if data := objects.data["bucket/"+chunkKey("gen")]; len(data) == 0 || !json.Valid(data) {
		t.Fatal("missing generation artifact")
	}

	delete(objects.data, "source/v4")
	parsed := objects.data["bucket/"+parseKey]
	mock.ExpectQuery("FROM knowledge_parse_artifact").WithArgs(20, 4, sourceHash, parserVersion, parseSchema).
		WillReturnRows(sqlmock.NewRows([]string{"key", "digest"}).AddRow(parseKey, checksum(parsed)))
	blocks, err := s.parsed(t.Context(), j, source{checksum: sourceHash})
	if err != nil || len(blocks) != 2 || blocks[0].Text != "Heading" || blocks[1].Text != "Body" {
		t.Fatalf("source reread or parse invalid: %#v, %v", blocks, err)
	}

	chunkJSON := objects.data["bucket/"+chunkKey("gen")]
	if _, err := s.ReadChunks(t.Context(), chunkKey("gen"), checksum(chunkJSON), 2); err == nil || !strings.Contains(err.Error(), "count") {
		t.Fatalf("accepted wrong chunk count: %v", err)
	}
	if _, err := s.ReadChunks(t.Context(), chunkKey("gen"), strings.Repeat("0", 64), 1); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("accepted wrong chunk hash: %v", err)
	}
}

func TestCleanupScansOrphanBuildingAndRechecksOwnershipAndActive(t *testing.T) {
	s, mock := mockService(t)
	objects := &objectMemory{data: map[string][]byte{}}
	vectors := &vectorMemory{}
	s.Objects, s.Vectors = objects, vectors
	for _, predicate := range []string{"g.status=0", "g.status IN (1,2)", "g.status=3", "s.active_generation_id=g.generation_id",
		"j.worker_token=g.worker_token", "j.running_lease_until>UTC_TIMESTAMP()"} {
		if !strings.Contains(cleanupEligible, predicate) {
			t.Fatalf("cleanup lacks guard %q", predicate)
		}
	}
	mock.ExpectQuery("SELECT g.generation_id FROM knowledge_index_generation g WHERE " + regexp.QuoteMeta(cleanupEligible)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("orphan").AddRow("active"))
	for _, gen := range []string{"orphan", "active"} {
		mock.ExpectBegin()
		mock.ExpectQuery("FROM knowledge_index_generation WHERE generation_id=.*FOR UPDATE").WithArgs(gen).
			WillReturnRows(sqlmock.NewRows([]string{"doc", "key", "config"}).AddRow(20, nil, nil))
		mock.ExpectQuery("SELECT id FROM document WHERE id=.*FOR UPDATE").WithArgs(20).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(20))
		claim := mock.ExpectExec("UPDATE knowledge_index_generation g SET status=3.*"+regexp.QuoteMeta(cleanupEligible)).
			WithArgs(prefixedID(""), gen)
		if gen == "orphan" {
			claim.WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()
			mock.ExpectExec("UPDATE knowledge_index_generation SET status=4").
				WithArgs(gen, prefixedID("")).WillReturnResult(sqlmock.NewResult(0, 1))
		} else {
			claim.WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectRollback()
		}
	}
	n, err := s.Cleanup(t.Context())
	if err != nil || n != 1 || len(vectors.deleted) != 1 || vectors.deleted[0] != s.Config.Collection+"/orphan" ||
		len(objects.removed) != 1 || objects.removed[0] != "bucket/knowledge/chunks/orphan.json" {
		t.Fatalf("cleaned=%d vectors=%v objects=%v err=%v", n, vectors.deleted, objects.removed, err)
	}
}

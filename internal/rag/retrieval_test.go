package rag

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

type denseFunc func(context.Context, string, int64, []float32, int) ([]candidate, error)

func (f denseFunc) Search(ctx context.Context, collection string, workspace int64, query []float32, limit int) ([]candidate, error) {
	return f(ctx, collection, workspace, query, limit)
}

type searchEmbedder struct{}

func (searchEmbedder) Embed(_ context.Context, cfg EmbeddingConfig, text []string) ([][]float32, error) {
	return [][]float32{make([]float32, cfg.Dimension)}, nil
}

type stubReranker struct {
	enabled bool
	score   func([]string) ([]float64, error)
}

func (r stubReranker) Enabled() bool { return r.enabled }
func (r stubReranker) Scores(_ context.Context, _ string, text []string) ([]float64, error) {
	return r.score(text)
}

func testState(id int64, count int) documentState {
	n := func(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: true} }
	str := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	return documentState{
		id: id, parentID: 1, revision: 8, code: fmt.Sprintf("doc-%d", id), title: "MySQL title", status: 2,
		versionNo: n(4), versionID: n(700 + id), generation: str(fmt.Sprintf("gen-%d", id)), artifactKey: str(fmt.Sprintf("artifact-%d", id)),
		artifactChecksum: str("checksum"), generationStatus: n(1), generationWorkspace: n(10), generationDocument: n(id),
		generationVersion: n(4), generationRevision: n(8), configID: n(12), chunkCount: n(int64(count)), workspaceID: 10, folderActive: true,
	}
}

func testCandidate(d documentState, chunk int, body string, score float64) candidate {
	c := d.candidate(Chunk{ChunkNo: chunk, Text: body, HeadingPath: []string{"Overview", "Details"}})
	c.Score = score
	return c
}

func searchConfig() EmbeddingConfig {
	cfg := DefaultEmbeddingConfig()
	cfg.ID, cfg.Dimension = 12, 2
	return cfg
}

func expectRetrievalState(mock sqlmock.Sqlmock, cfg EmbeddingConfig, queries string, docs ...documentState) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT owner_user_id FROM workspace WHERE id=? AND status=0")).WithArgs(10).
		WillReturnRows(sqlmock.NewRows([]string{"owner"}).AddRow(123))
	mock.ExpectQuery("FROM knowledge_serving_vector_space s JOIN knowledge_embedding_config").
		WillReturnRows(sqlmock.NewRows([]string{"id", "provider", "model", "dimension", "distance", "collection", "hash"}).
			AddRow(cfg.ID, cfg.Provider, cfg.Model, cfg.Dimension, cfg.Distance, cfg.Collection, cfg.Hash()))
	if queries != "" {
		rows := sqlmock.NewRows(strings.Fields("id code title parent status version rev version_id active generation_status workspace document gen_version gen_rev config count artifact checksum"))
		for _, d := range docs {
			rows.AddRow(d.id, d.code, d.title, d.parentID, d.status, d.versionNo, d.revision, d.versionID, d.generation, d.generationStatus,
				d.generationWorkspace, d.generationDocument, d.generationVersion, d.generationRevision, d.configID, d.chunkCount, d.artifactKey, d.artifactChecksum)
		}
		mock.ExpectQuery(regexp.QuoteMeta("WHERE d.workspace_id=? AND d.id IN (" + queries + ")")).WillReturnRows(rows)
		if len(docs) > 0 {
			mock.ExpectQuery(regexp.QuoteMeta("SELECT id,parent_id,is_root FROM folder WHERE workspace_id=? AND status=0")).WithArgs(10).
				WillReturnRows(sqlmock.NewRows([]string{"id", "parent", "root"}).AddRow(1, nil, true))
		}
	}
	mock.ExpectCommit()
}

func TestSearchRechecksSelectedHitsWithoutBackfill(t *testing.T) {
	for _, mode := range []string{"deleted", "new version identity", "new generation", "new serving config", "workspace lost"} {
		t.Run(mode, func(t *testing.T) {
			index, mock := mockService(t)
			index.Embedder = searchEmbedder{}
			a, b := testState(20, 1), testState(21, 1)
			cfg := searchConfig()
			expectRetrievalState(mock, cfg, "")
			expectRetrievalState(mock, cfg, "?,?", a, b)
			dense := denseFunc(func(_ context.Context, collection string, workspace int64, vector []float32, limit int) ([]candidate, error) {
				if collection != cfg.Collection || workspace != 10 || len(vector) != 2 || limit != 30 {
					t.Fatalf("unexpected dense query %s %d %v %d", collection, workspace, vector, limit)
				}
				return []candidate{testCandidate(a, 0, "first", .8), testCandidate(b, 0, "second", .7)}, nil
			})
			service := &RetrievalService{index: index, authority: mysqlRetrievalAuthority{index}, dense: dense,
				sparse: newBM25(BM25Options{Disabled: true}, nil), rerankWeight: 1}
			service.reranker = stubReranker{true, func(texts []string) ([]float64, error) {
				if !slices.Equal(texts, []string{"标题：MySQL title\n章节：Overview / Details\n正文：first", "标题：MySQL title\n章节：Overview / Details\n正文：second"}) {
					t.Fatalf("wrong rerank documents: %v", texts)
				}
				switch mode {
				case "deleted":
					b.status = 3
				case "new version identity":
					b.versionID.Int64++
				case "new generation":
					b.generation.String = "replacement"
				case "new serving config":
					cfg.ID++
				case "workspace lost":
					mock.ExpectBegin()
					mock.ExpectQuery("SELECT owner_user_id FROM workspace").WithArgs(10).WillReturnError(sql.ErrNoRows)
					mock.ExpectRollback()
					return []float64{.1, .9}, nil
				}
				expectRetrievalState(mock, cfg, "?", b)
				return []float64{.1, .9}, nil
			}}
			hits, err := service.Search(t.Context(), 123, 10, "query", SearchOptions{TopK: 1})
			if err != nil || len(hits) != 0 {
				t.Fatalf("search leaked stale hit or backfilled: %v, %v", hits, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSearchRejectsNonOwnerBeforeRecall(t *testing.T) {
	index, mock := mockService(t)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT owner_user_id FROM workspace").WithArgs(10).
		WillReturnRows(sqlmock.NewRows([]string{"owner"}).AddRow(123))
	mock.ExpectRollback()
	s := &RetrievalService{authority: mysqlRetrievalAuthority{index}}
	hits, err := s.Search(t.Context(), 999, 10, "query", SearchOptions{})
	if len(hits) != 0 || !errors.Is(err, ErrRetrievalForbidden) {
		t.Fatalf("non-owner search returned %v, %v", hits, err)
	}
}

func TestSearchUsesDenseWhileSparseSnapshotIsCold(t *testing.T) {
	s := evaluationFixture(t)
	s.sparse = newBM25(BM25Options{}, s.loadSnapshot)
	hits, err := s.Search(t.Context(), 123, 10, "query", SearchOptions{})
	if err != nil || len(hits) != 3 || hits[0].Score != .93 {
		t.Fatalf("cold hybrid search returned %+v, %v", hits, err)
	}
}

func TestFolderChainRejectsDetachedAndCyclicFolders(t *testing.T) {
	parent := func(id int64) sql.NullInt64 { return sql.NullInt64{Int64: id, Valid: true} }
	folders := map[int64]retrievalFolder{
		1: {root: true}, 2: {parent: parent(1)}, 3: {parent: parent(4)}, 4: {parent: parent(3)}, 5: {parent: parent(20)},
		6: {parent: parent(1), root: true}, 7: {},
	}
	for i := int64(1); i <= 7; i++ {
		if folderChainActive(i, folders) != (i <= 2) {
			t.Errorf("folder %d has incorrect reachability", i)
		}
	}
}

func TestFusionUsesRanksAndDeduplicates(t *testing.T) {
	doc := testState(20, 3)
	a, b, c := testCandidate(doc, 0, "a", 900), testCandidate(doc, 1, "b", .0001), testCandidate(doc, 2, "c", 93)
	fused := fuse([]candidate{a, b, b}, []candidate{c, b, a}, 3)
	if len(fused) != 3 || fused[0].key() != a.key() || fused[1].key() != b.key() || fused[2].key() != c.key() ||
		math.Abs(fused[0].Score-(1.0/61+1.0/63)) > 1e-12 || math.Abs(fused[1].Score-2.0/62) > 1e-12 {
		t.Fatalf("unexpected RRF order or scores: %+v", fused)
	}
}

type memoryAuthority struct {
	docs map[int64]documentState
}

func (a memoryAuthority) owner(context.Context, int64) (int64, error) { return 123, nil }
func (a memoryAuthority) state(_ context.Context, _ int64, _ int64, filter documentFilter) (EmbeddingConfig, map[int64]documentState, error) {
	docs := map[int64]documentState{}
	for id, d := range a.docs {
		if filter.activeOnly || slices.Contains(filter.ids, id) || slices.Contains(filter.codes, d.code) {
			docs[id] = d
		}
	}
	return searchConfig(), docs, nil
}

func evaluationFixture(t *testing.T) *RetrievalService {
	t.Helper()
	a, b := testState(20, 3), testState(21, 1)
	objects := &objectMemory{data: map[string][]byte{}}
	for _, d := range []*documentState{&a, &b} {
		chunks := make([]Chunk, d.chunkCount.Int64)
		for i := range chunks {
			chunks[i] = Chunk{GenerationID: d.generation.String, DocumentID: d.id, VersionNo: d.versionNo.Int64, ChunkNo: i,
				Text: fmt.Sprintf("query artifact %d-%d", d.id, i), HeadingPath: []string{"Artifact"}, ContentHash: "body-hash"}
		}
		raw, err := json.Marshal(chunks)
		if err != nil {
			t.Fatal(err)
		}
		objects.data["bucket/"+d.artifactKey.String] = raw
		d.artifactChecksum.String = checksum(raw)
	}
	s := &RetrievalService{
		index: &Service{Embedder: searchEmbedder{}, Objects: objects, Bucket: "bucket"}, authority: memoryAuthority{map[int64]documentState{a.id: a, b.id: b}},
		dense: denseFunc(func(context.Context, string, int64, []float32, int) ([]candidate, error) {
			return []candidate{testCandidate(a, 0, "query alpha", .93), testCandidate(a, 1, "query beta", .89), testCandidate(a, 2, "query gamma", .87)}, nil
		}),
		rerankWeight: 1,
	}
	s.sparse = newBM25(BM25Options{}, s.loadSnapshot)
	snap, err := s.loadSnapshot(t.Context(), 10, s.sparse.options, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.sparse.prepare(10, 12).snapshot.Store(snap)
	return s
}

func TestSearchRerankEnabledDisabledAndFailure(t *testing.T) {
	for _, mode := range []string{"enabled", "disabled", "failed", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			s := evaluationFixture(t)
			calls := 0
			s.reranker = stubReranker{mode != "disabled", func(texts []string) ([]float64, error) {
				calls++
				if len(texts) != 4 {
					t.Fatalf("reranker got %d authorized chunks", len(texts))
				}
				switch mode {
				case "failed":
					return nil, errors.New("provider failed")
				case "incomplete":
					return []float64{.5}, nil
				}
				return []float64{.2, .3, .4, .9}, nil
			}}
			hits, err := s.Search(t.Context(), 123, 10, "query", SearchOptions{TopK: 1})
			want := int64(20)
			if mode == "enabled" {
				want = 21
			}
			if err != nil || len(hits) != 1 || hits[0].DocumentID != want || hits[0].VersionID != 700+want ||
				(mode == "disabled" && calls != 0) || (mode != "disabled" && calls != 1) {
				t.Fatalf("rerank result %+v, error %v, calls %d", hits, err, calls)
			}
		})
	}
}

func TestQdrantSearchScopesWorkspaceAndRejectsIncompletePayload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/collections/serving/points/search" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Filter struct {
				Must []struct {
					Key   string
					Match struct{ Value int64 }
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		must := body.Filter.Must
		if len(must) != 1 || must[0].Key != "workspace_id" || must[0].Match.Value != 10 {
			t.Errorf("wrong workspace filter %+v", body)
		}
		fmt.Fprint(w, `{"result":[
			{"score":0.5,"payload":{"workspace_id":10,"document_id":20,"version_no":4,"generation_id":"g","chunk_no":0,"index_input_revision":8,"body":"content"}},
			{"score":0.4,"payload":{"workspace_id":10,"document_id":20,"version_no":4,"generation_id":"g","index_input_revision":8}},
			{"score":0.3,"payload":{"workspace_id":99,"document_id":20,"version_no":4,"generation_id":"g","chunk_no":0,"index_input_revision":8}}
		]}`)
	}))
	defer server.Close()
	points, err := (Qdrant{URL: server.URL, Client: server.Client()}).Search(t.Context(), "serving", 10, []float32{.1}, 30)
	if err != nil || len(points) != 1 || points[0].Payload.Revision != 8 || points[0].Payload.ChunkNo != 0 || points[0].Payload.Body != "content" {
		t.Fatalf("unexpected Qdrant reply %+v, %v", points, err)
	}
}

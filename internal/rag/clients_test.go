package rag

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestConfigHashAndPointIDJavaCompatibility(t *testing.T) {
	if got := DefaultEmbeddingConfig().Hash(); got != "0f85ca4e44ec1a2bcdb1477d579e89768216ff402bdaacd7626840a75dd91ed7" {
		t.Fatalf("config hash=%s", got)
	}
	if got := PointID("gen", 0); got != "89fe747e-b3b2-3809-85df-975901eec71c" {
		t.Fatalf("point id=%s", got)
	}
}

func TestDashScopeValidatesAndOrdersEmbeddings(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		succeeds       bool
	}{
		{"out of order", `{"data":[{"index":1,"embedding":[3,4]},{"index":0,"embedding":[1,2]}]}`, true},
		{"duplicate", `{"data":[{"index":0,"embedding":[1,2]},{"index":0,"embedding":[3,4]}]}`, false},
		{"dimension", `{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[3,4]}]}`, false},
		{"null coordinate", `{"data":[{"index":0,"embedding":[1,null]},{"index":1,"embedding":[3,4]}]}`, false},
		{"nonfinite", `{"data":[{"index":0,"embedding":[1,1e100]},{"index":1,"embedding":[3,4]}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Model      string
					Dimensions int
					Input      []string
				}
				if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer test-key" ||
					json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "model" || body.Dimensions != 2 ||
					!reflect.DeepEqual(body.Input, []string{"first", "second"}) {
					t.Error("invalid DashScope request")
				}
				fmt.Fprint(w, tc.response)
			}))
			defer server.Close()
			cfg := EmbeddingConfig{Model: "model", Dimension: 2}
			got, err := (DashScope{URL: server.URL, APIKey: "test-key", Client: server.Client()}).Embed(t.Context(), cfg, []string{"first", "second"})
			if (err == nil) != tc.succeeds || (tc.succeeds && !reflect.DeepEqual(got, [][]float32{{1, 2}, {3, 4}})) {
				t.Fatalf("vectors=%v err=%v", got, err)
			}
		})
	}
	if err := validateVectors([][]float32{{float32(math.NaN())}}, 1, 1); err == nil {
		t.Fatal("accepted NaN from alternate embedder")
	}
}

func TestSiliconFlowEmbeddingWireContract(t *testing.T) {
	cfg := SiliconFlowEmbeddingConfig()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != "Bearer test" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || !reflect.DeepEqual(body, map[string]any{
			"model": "BAAI/bge-m3", "input": []any{"first", "second"},
		}) {
			t.Error("invalid SiliconFlow embedding request")
		}
		first, second := make([]float32, 1024), make([]float32, 1024)
		first[0], second[0] = 1, 2
		json.NewEncoder(w).Encode(map[string]any{"data": []any{
			map[string]any{"index": 1, "embedding": second}, map[string]any{"index": 0, "embedding": first},
		}})
	}))
	defer server.Close()
	client := SiliconFlow{URL: server.URL + "/v1/embeddings", APIKey: "test", Client: server.Client()}
	got, err := client.Embed(t.Context(), cfg, []string{"first", "second"})
	if err != nil || len(got) != 2 || len(got[0]) != 1024 || len(got[1]) != 1024 || got[0][0] != 1 || got[1][0] != 2 {
		t.Fatalf("invalid SiliconFlow embedding result: %v", err)
	}
	if _, err := client.Embed(t.Context(), DefaultEmbeddingConfig(), []string{"first"}); err == nil {
		t.Fatal("accepted a DashScope vector space")
	}
}

func TestQdrantPayloadIntegrityAndCleanup(t *testing.T) {
	cfg := DefaultEmbeddingConfig()
	id, other := PointID("gen", 0), PointID("gen", 1)
	const prefix = "/collections/hex_workspace_rag_v1"
	created, deleted := false, false
	count, returned := 1, id
	var state sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state.Lock()
		defer state.Unlock()
		if r.Header.Get("api-key") != "test-qdrant" {
			t.Error("missing Qdrant api-key")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET " + prefix:
			if !created {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprint(w, `{"result":{"config":{"params":{"vectors":{"size":1024,"distance":"Cosine"}}}}}`)
		case "PUT " + prefix:
			var body struct {
				Vectors struct {
					Size     int
					Distance string
				}
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Vectors.Size != 1024 || body.Vectors.Distance != "Cosine" {
				t.Error("incorrect collection parameters")
			}
			created = true
			fmt.Fprint(w, "{}")
		case "PUT " + prefix + "/points":
			var body struct {
				Points []struct {
					ID      string
					Payload map[string]any
				}
			}
			dec := json.NewDecoder(r.Body)
			dec.UseNumber()
			if err := dec.Decode(&body); err != nil || len(body.Points) != 1 {
				t.Errorf("bad points request: %v", err)
				return
			}
			want := map[string]any{
				"workspace_id": json.Number("9007199254740993"), "document_id": json.Number("9"), "version_no": json.Number("2"),
				"index_input_revision": json.Number("3"), "generation_id": "gen", "chunk_no": json.Number("0"), "document_code": "doc",
				"heading_path": []any{"A", "B"}, "body": "text", "page_start": json.Number("1"), "page_end": nil, "content_hash": "hash", "embedding_config_id": json.Number("6"),
			}
			if body.Points[0].ID != id || r.URL.Query().Get("wait") != "true" || !reflect.DeepEqual(body.Points[0].Payload, want) {
				t.Errorf("wrong point or wait: %#v", body)
			}
			fmt.Fprint(w, "{}")
		case "POST " + prefix + "/points/count", "POST " + prefix + "/points/delete":
			var body struct {
				Filter struct {
					Must []struct {
						Key   string
						Match struct{ Value string }
					}
				}
				Exact bool
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Filter.Must) != 1 ||
				body.Filter.Must[0].Key != "generation_id" || body.Filter.Must[0].Match.Value != "gen" {
				t.Error("generation filter missing")
			}
			if strings.HasSuffix(r.URL.Path, "/delete") {
				if r.URL.Query().Get("wait") != "true" {
					t.Error("delete did not wait")
				}
				deleted = true
				fmt.Fprint(w, "{}")
			} else {
				if !body.Exact {
					t.Error("count is approximate")
				}
				if deleted {
					fmt.Fprint(w, `{"result":{"count":0}}`)
					return
				}
				fmt.Fprintf(w, `{"result":{"count":%d}}`, count)
			}
		case "POST " + prefix + "/points":
			var body struct{ IDs []string }
			if json.NewDecoder(r.Body).Decode(&body) != nil || !reflect.DeepEqual(body.IDs, []string{id}) {
				t.Error("point IDs missing")
			}
			fmt.Fprintf(w, `{"result":[{"id":%q,"payload":{"generation_id":"gen"}}]}`, returned)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	q := Qdrant{URL: server.URL, APIKey: "test-qdrant", Client: server.Client()}
	if err := q.Ensure(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	badCfg := cfg
	badCfg.Dimension = 3
	if err := q.Ensure(t.Context(), badCfg); err == nil {
		t.Fatal("accepted incompatible collection")
	}
	point := VectorPoint{ID: id, Vector: []float32{1}, Payload: PointPayload{
		WorkspaceID: 9007199254740993, DocumentID: 9, VersionNo: 2, Revision: 3, GenerationID: "gen",
		DocumentCode: "doc", HeadingPath: []string{"A", "B"}, Body: "text", PageStart: new(1),
		ContentHash: "hash", EmbeddingConfigID: 6,
	}}
	if err := q.Upsert(t.Context(), cfg.Collection, []VectorPoint{point}); err != nil {
		t.Fatal(err)
	}
	if err := q.Verify(t.Context(), cfg.Collection, "gen", []string{id}); err != nil {
		t.Fatal(err)
	}
	state.Lock()
	returned = other
	state.Unlock()
	if err := q.Verify(t.Context(), cfg.Collection, "gen", []string{id}); err == nil {
		t.Fatal("accepted wrong ID at correct count")
	}
	state.Lock()
	count = 2
	state.Unlock()
	if err := q.Verify(t.Context(), cfg.Collection, "gen", []string{id}); err == nil {
		t.Fatal("accepted extra point")
	}
	if err := q.Delete(t.Context(), cfg.Collection, "gen"); err != nil {
		t.Fatal(err)
	}
}

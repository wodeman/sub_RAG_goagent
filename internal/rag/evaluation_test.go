package rag

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func evaluationPost(mux http.Handler, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, evaluationPath+path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func TestEvaluationRoutesAuthenticateBeforeDecoding(t *testing.T) {
	for _, secret := range []string{"", "eval-secret"} {
		mux := http.NewServeMux()
		(&RetrievalService{}).RegisterEvaluationRoutes(mux, secret)
		for _, path := range []string{"", "/ab", "/chunks-topk", "/candidates", "/readiness", "/hybrid-status", "/chunks", "/rerank"} {
			if w := evaluationPost(mux, path, "user-jwt", "malformed"); w.Code != 401 || w.Body.Len() != 0 {
				t.Fatalf("%s accepted a user credential: %d %q", path, w.Code, w.Body.String())
			}
			if secret != "" {
				if w := evaluationPost(mux, path, secret, "malformed"); w.Code != 400 {
					t.Fatalf("%s accepted malformed body: %d", path, w.Code)
				}
			}
		}
	}
}

func TestEvaluationProfilesAndTrace(t *testing.T) {
	s := evaluationFixture(t)
	s.reranker = stubReranker{true, func(p []string) ([]float64, error) {
		scores := make([]float64, len(p))
		for i := range scores {
			scores[i] = float64(i)
		}
		return scores, nil
	}}
	mux := http.NewServeMux()
	s.RegisterEvaluationRoutes(mux, "eval")
	for _, tc := range []struct {
		path, params, variant              string
		dense, sparse, hits, documentLimit int
		reranked                           bool
	}{
		{"", `"mode":"dense"`, "", 3, 0, 3, 0, false},
		{"", `"mode":"bm25"`, "", 0, 4, 4, 0, false},
		{"", `"mode":"hybrid"`, "", 3, 4, 4, 0, false},
		{"", `"mode":"rerank"`, "", 3, 4, 4, 0, true},
		{"/ab", `"variant":"A"`, "A", 3, 0, 2, 2, true},
		{"/ab", `"variant":"B"`, "B", 3, 4, 3, 2, true},
		{"/candidates", `"topK":5`, "", 3, 0, 3, 0, false},
		{"/chunks-topk", `"candidateLimit":30,"topK":5`, "HYBRID_CHUNK_TOPK", 3, 4, 4, 5, true},
	} {
		t.Run(tc.path+tc.params, func(t *testing.T) {
			w := evaluationPost(mux, tc.path, "eval", `{"workspaceId":10,"query":"query",`+tc.params+`}`)
			var result searchResult
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
				t.Fatalf("invalid response %d %s", w.Code, w.Body)
			}
			d := result.Diagnostics
			if d.Dense == nil || d.Sparse == nil || d.Fused == nil || d.Authorized == nil || d.Reranked == nil || d.RerankedChunks == nil || d.Final == nil ||
				len(d.Dense) != tc.dense || len(d.Sparse) != tc.sparse || len(d.Final) != tc.hits || len(result.Hits) != tc.hits ||
				(len(d.RerankedChunks) > 0) != tc.reranked || len(d.Fused) != len(d.Authorized) || result.Hits[0].VersionID == 0 {
				t.Fatalf("unexpected evaluation trace: %s", w.Body)
			}
			if tc.variant != "" && (result.Profile["variant"] != tc.variant || result.Profile["maxChunksPerDocument"] != float64(tc.documentLimit)) {
				t.Fatalf("unexpected evaluation profile: %v", result.Profile)
			}
			if tc.reranked && (d.Reranked[0].GenerationID != nil || d.Reranked[0].ChunkNo != nil || d.RerankedChunks[0].ChunkNo == nil) {
				t.Fatalf("invalid rerank trace format %s", w.Body)
			}
			var raw map[string]json.RawMessage
			_ = json.Unmarshal(w.Body.Bytes(), &raw)
			var times map[string]float64
			_ = json.Unmarshal(raw["timingMs"], &times)
			if len(times) != 7 {
				t.Fatalf("missing timings: %s", raw["timingMs"])
			}
		})
	}
	for _, invalid := range []struct{ path, body string }{
		{"/ab", `{"workspaceId":10,"query":"query","variant":"C"}`},
		{"/chunks-topk", `{"workspaceId":10,"query":"query","candidateLimit":60,"topK":5}`},
		{"", `{"workspaceId":10,"query":"query","topK":0}`},
	} {
		if w := evaluationPost(mux, invalid.path, "eval", invalid.body); w.Code != 400 {
			t.Fatalf("unexpected invalid input response %d %s", w.Code, w.Body)
		}
	}
}

func TestEvaluationCorpusAndRerankRebuildsTextFromArtifacts(t *testing.T) {
	s := evaluationFixture(t)
	mux := http.NewServeMux()
	s.RegisterEvaluationRoutes(mux, "eval")
	w := evaluationPost(mux, "/readiness", "eval", `{"workspaceId":10,"documentCodes":["doc-20","missing",""]}`)
	var ready struct{ Documents []readinessRow }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &ready) != nil || len(ready.Documents) != 3 || !ready.Documents[0].Ready ||
		*ready.Documents[0].VersionID != 720 || ready.Documents[1].Reason != "DOCUMENT_NOT_FOUND" || ready.Documents[2].Reason != "DOCUMENT_CODE_INVALID" {
		t.Fatalf("invalid readiness %d %s", w.Code, w.Body)
	}
	w = evaluationPost(mux, "/hybrid-status", "eval", `{"workspaceId":10,"documentCodes":["doc-20"]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), checksum([]byte("gen-20\ngen-21"))) || !strings.Contains(w.Body.String(), `"documentLimitPolicy":"NONE"`) {
		t.Fatalf("invalid snapshot status %d %s", w.Code, w.Body)
	}
	w = evaluationPost(mux, "/chunks", "eval", `{"workspaceId":10,"documentCodes":["doc-20"]}`)
	var chunks struct{ Chunks []evaluationChunk }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &chunks) != nil || len(chunks.Chunks) != 3 || chunks.Chunks[0].ContentHash != "body-hash" {
		t.Fatalf("invalid corpus chunks %d %s", w.Code, w.Body)
	}

	template := `{"workspaceId":10,"query":"query","topK":1,"inputVariant":%q,"candidates":[
		{"documentCode":"doc-20","generationId":"gen-20","chunkNo":1,"rank":2,"score":0.1,"content":"injected"},
		{"documentCode":"doc-20","generationId":"gen-20","chunkNo":0,"rank":1,"score":0.2}]}`
	for _, variant := range []string{"RAW_CHUNK", "STRUCTURAL_CONTEXT"} {
		s.reranker = stubReranker{true, func(p []string) ([]float64, error) {
			want := "query artifact 20-0"
			if variant != "RAW_CHUNK" {
				want = "标题：MySQL title\n章节：Artifact\n正文：" + want
			}
			if len(p) != 2 || p[0] != want || strings.Contains(p[1], "injected") {
				t.Fatalf("invalid rerank input %v", p)
			}
			return []float64{.2, .9}, nil
		}}
		w = evaluationPost(mux, "/rerank", "eval", fmt.Sprintf(template, variant))
		var result struct {
			RerankApplied bool
			InputVariant  string
			Candidates    []rank
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || !result.RerankApplied || result.InputVariant != variant ||
			len(result.Candidates) != 1 || *result.Candidates[0].ChunkNo != 1 || result.Candidates[0].Score != .9 {
			t.Fatalf("invalid replay result %d %s", w.Code, w.Body)
		}
	}
	bad := strings.Replace(fmt.Sprintf(template, "RAW_CHUNK"), "gen-20", "stale-generation", 1)
	if w = evaluationPost(mux, "/rerank", "eval", bad); w.Code != 400 {
		t.Fatalf("stale chunk admitted: %d %s", w.Code, w.Body)
	}
}

func TestDashScopeRerankWireContract(t *testing.T) {
	var invalid atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string
			Input struct {
				Query     string
				Documents []string
			}
			Parameters map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if r.Header.Get("Authorization") != "Bearer test" || body.Model != "qwen3-rerank" || body.Input.Query != "query" ||
			len(body.Input.Documents) != 2 || body.Parameters["top_n"] != float64(2) || body.Parameters["return_documents"] != false {
			t.Errorf("unexpected DashScope request: %+v", body)
		}
		if invalid.Load() {
			fmt.Fprint(w, `{"results":[{"index":1,"relevance_score":0.7},{"index":1,"relevance_score":0.2}]}`)
		} else {
			fmt.Fprint(w, `{"output":{"results":[{"index":1,"relevance_score":0.7},{"index":0,"relevance_score":0.2}]}}`)
		}
	}))
	defer server.Close()
	d := DashScopeReranker{URL: server.URL, APIKey: "test", Active: true, Client: server.Client()}
	got, err := d.Scores(t.Context(), "query", []string{"a", "b"})
	if err != nil || len(got) != 2 || got[0] != .2 || got[1] != .7 {
		t.Fatalf("wrong DashScope result %v %v", got, err)
	}
	invalid.Store(true)
	if _, err = d.Scores(t.Context(), "query", []string{"a", "b"}); err == nil {
		t.Fatal("duplicate DashScope indexes accepted")
	}
}

func TestSiliconFlowRerankWireContract(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Method != http.MethodPost || r.URL.Path != "/v1/rerank" || r.Header.Get("Authorization") != "Bearer test" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 4 ||
			body["model"] != "BAAI/bge-reranker-v2-m3" || body["query"] != "query" || body["top_n"] != float64(2) ||
			!reflect.DeepEqual(body["documents"], []any{"a", "b"}) {
			t.Error("invalid SiliconFlow rerank request")
		}
		fmt.Fprint(w, `{"results":[{"index":1,"relevance_score":0.7},{"index":0,"relevance_score":0.2}]}`)
	}))
	defer server.Close()
	client := SiliconFlowReranker{URL: server.URL + "/v1/rerank", APIKey: "test", Active: true, Client: server.Client()}
	got, err := client.Scores(t.Context(), "query", []string{"a", "b"})
	if err != nil || !slices.Equal(got, []float64{.2, .7}) {
		t.Fatalf("invalid SiliconFlow rerank result %v %v", got, err)
	}
}

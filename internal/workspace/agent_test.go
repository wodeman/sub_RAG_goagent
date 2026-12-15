package workspace

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/config"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestAgentRoutesUseIndependentTokensAndOriginalEnvelopes(t *testing.T) {
	db, mock := mockDB(t)
	_, cache := testRedis(t)
	user := user{ID: 7, Username: "owner", Status: "ACTIVE"}
	s := &Server{db: db, users: &testUsers{user: user}, sessions: redisSessions{cache}, cfg: config.Config{
		JWTSecret: "test-key", HexgentLifecycleToken: "callback", HexgentCapabilityToken: "capability", MaxUploadBytes: 1 << 20,
	}}
	now := time.Now()
	access, err := s.signToken(user, "ACCESS", "sid", now, now.Add(time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	handler := s.Handler()
	for _, test := range []struct{ path, token string }{
		{"/internal/v1/agent-runs/lifecycle", "capability"}, {"/internal/v1/agent-runs/permissions", "capability"},
		{"/internal/agent/capabilities/invoke", "callback"}, {"/api/agent-runs/r/events", "callback"},
	} {
		method := "POST"
		if strings.HasSuffix(test.path, "/events") {
			method = "GET"
		}
		r := httptest.NewRequest(method, test.path, nil)
		r.Header.Set("Authorization", "Bearer "+test.token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s got %d", test.path, w.Code)
		}
	}
	expectWorkspaceOwner(mock)
	mock.ExpectExec("INSERT INTO workspace_conversation").WithArgs(sqlmock.AnyArg(), 5, 7, "Workspace Agent", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	create := httptest.NewRequest("POST", "/api/v1/workspaces/5/conversations", strings.NewReader(`{"data":{"title":"Workspace Agent"}}`))
	create.Header.Set("Authorization", "Bearer "+access)
	_, data := request(t, handler, create, 200, "0000")
	if !strings.Contains(string(data), `"conversationId"`) || !strings.Contains(string(data), `"workspaceId":5`) {
		t.Fatal(string(data))
	}

	runRows := func() *sqlmock.Rows {
		return sqlmock.NewRows(strings.Fields("run conversation workspace user status instruction tools sequence version created finished code message")).
			AddRow("run-1", "conv-1", 5, 7, 1, "hello", `["get_document"]`, 0, 0, now, nil, nil, nil)
	}
	mock.ExpectQuery("FROM agent_run WHERE run_id=").WithArgs("run-1").WillReturnRows(runRows())
	mock.ExpectExec("INSERT INTO agent_run_permission_request").WithArgs("p1", "run-1", "create_document", nil).
		WillReturnResult(sqlmock.NewResult(1, 1))
	permission := httptest.NewRequest("POST", "/internal/v1/agent-runs/permissions", strings.NewReader(
		`{"integrationRunId":"run-1","requestId":"p1","toolName":"create_document","createdAt":"2026-12-10T00:00:00Z"}`))
	permission.Header.Set("Authorization", "Bearer callback")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, permission)
	if w.Code != 200 || w.Body.Len() != 0 {
		t.Fatalf("callback: %d %s", w.Code, w.Body)
	}

	mock.ExpectQuery("FROM agent_run WHERE run_id=").WithArgs("run-1").WillReturnRows(runRows())
	capability := httptest.NewRequest("POST", "/internal/agent/capabilities/invoke", strings.NewReader(
		`{"protocolVersion":"v1","runId":"run-1","callId":"call-1","capability":"create_document","arguments":{}}`))
	capability.Header.Set("Authorization", "Bearer capability")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, capability)
	var result agent.CapabilityResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Status != "DENIED" ||
		result.Error == nil || result.Error.Code != "CAPABILITY_NOT_ALLOWED" || result.Protocol != "v1" || result.CallID != "call-1" || result.RunID != "run-1" {
		t.Fatalf("capability: %d %s", w.Code, w.Body)
	}
}

func TestCapabilityFolderAndHistoricalVersion(t *testing.T) {
	db, mock := mockDB(t)
	content := []byte("Previous heading\r\nfirst line\r\nsecond line")
	s := &Server{db: db, objects: &memoryObjects{paths: map[string][]byte{"bucket/version1": content, "bucket/version2": []byte("new version")}},
		cfg: config.Config{MaxUploadBytes: 1 << 20}}
	run := agent.Run{ID: "run-1", WorkspaceID: 5, UserID: 7}
	expectWorkspaceOwner(mock)
	mock.ExpectBegin()
	expectRoot(mock)
	mock.ExpectQuery("SELECT item_type,id,item_name,version_id").WithArgs(5, 11, 5, 11, 7, 3).
		WillReturnRows(sqlmock.NewRows(strings.Fields("kind id name version")).AddRow(0, 12, "a folder", nil).
			AddRow(1, 23, "notes.md", 43).AddRow(1, 24, "other.md", 44))
	mock.ExpectRollback()
	list, err := s.capabilityList(t.Context(), run, agent.CapabilityRequest{Args: []byte(`{"folderId":11,"limit":2,"workspaceId":500}`)})
	if err != nil {
		t.Fatal(err)
	}
	listing := list.(map[string]any)
	items := listing["items"].([]capabilityFolderItem)
	if len(items) != 2 || items[0].Type != "folder" || items[1].Version == nil || *items[1].Version != 43 || listing["truncated"] != true {
		t.Fatalf("listing %+v", listing)
	}

	expectWorkspaceOwner(mock)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT d.parent_id,d.title,d.file_name").WithArgs(23, 42, 5, 7).
		WillReturnRows(sqlmock.NewRows(strings.Fields("parent title file bucket path type hash")).
			AddRow(11, "notes", "notes.md", "bucket", "version1", markdownType, digestBytes(content)))
	expectRoot(mock)
	mock.ExpectCommit()
	value, err := s.capabilityGet(t.Context(), run, agent.CapabilityRequest{Args: []byte(`{"documentId":23,"versionId":42,"startLine":2,"lineCount":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	page := value.(versionPage)
	if page.DocumentID != 23 || page.VersionID != 42 || page.Content != "first line" || page.End != 2 || !page.More {
		t.Fatalf("page %+v", page)
	}
	last := paginateVersion(versionPage{Start: 12}, "one", 1)
	if last.End != 11 || last.More || last.Content != "" {
		t.Fatalf("out of range: %+v", last)
	}
}

func mutationRows(name, fingerprint string, status int, previous, version any, target int) *sqlmock.Rows {
	return sqlmock.NewRows(strings.Fields("capability fingerprint status document previous version target code message expired")).
		AddRow(name, fingerprint, status, 23, previous, version, target, nil, nil, true)
}

func TestCapabilityMutationsShareDurableIdempotency(t *testing.T) {
	for _, scenario := range []struct {
		name, kind string
		legacy     bool
	}{
		{"create_document", "create_document", false},
		{"update_document", "update_document", false},
		{"recover_legacy_create", "create_document", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			kind := scenario.kind
			db, mock := mockDB(t)
			objects := &memoryObjects{paths: make(map[string][]byte)}
			s := &Server{db: db, locks: &testLock{}, objects: objects, cfg: config.Config{MinIOBucket: "bucket", MaxUploadBytes: 1 << 20}}
			run := agent.Run{ID: "run-1", WorkspaceID: 5, UserID: 7}
			req := agent.CapabilityRequest{RunID: run.ID, CallID: "call-1", Name: kind, Args: []byte(`{"parentFolderId":11,"title":"notes","content":"hello"}`)}
			create := kind == "create_document"
			version := 1
			var previous any
			if !create {
				req.Args = []byte(`{"documentId":23,"expectedVersionId":42,"content":"hello"}`)
				version = 2
				previous = 42
			}
			fingerprint, err := mutationFingerprint(req.Args)
			if err != nil {
				t.Fatal(err)
			}
			read := func() *sqlmock.ExpectedQuery {
				return mock.ExpectQuery("FROM capability_mutation_record WHERE run_id=").WithArgs(run.ID, req.CallID)
			}
			legacy := func() *sqlmock.Rows {
				return sqlmock.NewRows(strings.Fields("capability fingerprint status document previous version target code message expired")).
					AddRow(kind, fingerprint, mutationProcessing, nil, nil, nil, 1, nil, nil, true)
			}
			expectWorkspaceOwner(mock)
			if scenario.legacy {
				read().WillReturnRows(legacy())
				mock.ExpectQuery("SELECT id FROM document WHERE workspace_id=").WithArgs(5, 7, "agent:"+digestBytes([]byte("run-1:call-1"))).
					WillReturnError(sql.ErrNoRows)
			} else {
				read().WillReturnError(sql.ErrNoRows)
			}
			if !create {
				mock.ExpectQuery("SELECT document_code FROM document").WithArgs(23, 5, 7).
					WillReturnRows(sqlmock.NewRows([]string{"code"}).AddRow("doc_notes"))
			}
			expectTreeTx(mock)
			if scenario.legacy {
				read().WillReturnRows(legacy())
			} else {
				read().WillReturnError(sql.ErrNoRows)
			}
			if create {
				expectRoot(mock)
				mock.ExpectQuery("SELECT EXISTS").WithArgs(5, 11, "notes.md", 0).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
				mock.ExpectExec("INSERT INTO document ").WithArgs(sqlmock.AnyArg(), 5, 11, 7, "notes", "notes.md", true, "agent:"+digestBytes([]byte("run-1:call-1"))).
					WillReturnResult(sqlmock.NewResult(23, 1))
			} else {
				mock.ExpectQuery("SELECT id FROM document WHERE workspace_id=").WithArgs(5, "doc_notes").
					WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(23))
				mock.ExpectQuery(regexp.QuoteMeta(documentSelect+"d.workspace_id=? AND d.document_code=?")).WithArgs(5, "doc_notes").
					WillReturnRows(documentRows("doc_notes", "notes.md", 2, int64(1), int64(42)))
				expectRoot(mock)
				mock.ExpectExec("UPDATE document SET status=1").WithArgs(23, 1).WillReturnResult(sqlmock.NewResult(0, 1))
			}
			hash := digestBytes([]byte("hello"))
			mock.ExpectExec("INSERT INTO document_upload_task").WithArgs(sqlmock.AnyArg(), 23, version, 7, sqlmock.AnyArg(), sqlmock.AnyArg(),
				markdownType, "bucket", 5, hash, "", "", "").WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectExec("INSERT INTO document_upload_outbox_event").WillReturnResult(sqlmock.NewResult(1, 1))
			if scenario.legacy {
				mock.ExpectExec("UPDATE capability_mutation_record SET status=").WithArgs(mutationPending, 23, nil, version, run.ID, req.CallID).
					WillReturnResult(sqlmock.NewResult(0, 1))
			} else {
				mock.ExpectExec("INSERT INTO capability_mutation_record").WithArgs(run.ID, req.CallID, kind, fingerprint, mutationPending, 23, previous, version).
					WillReturnResult(sqlmock.NewResult(1, 1))
			}
			mock.ExpectCommit()
			// Simulate the asynchronous worker completing the task before the caller checks it.
			mock.ExpectQuery("SELECT t.task_code,t.status,t.content_hash").WithArgs(23, version, 5, 7).
				WillReturnRows(sqlmock.NewRows(strings.Fields("task status hash")).AddRow("upload-1", 2, hash))
			mock.ExpectQuery("SELECT id,content_hash FROM document_version").WithArgs(23, version).
				WillReturnRows(sqlmock.NewRows(strings.Fields("id hash")).AddRow(43, hash))
			mock.ExpectExec("UPDATE capability_mutation_record SET status=").WithArgs(mutationSucceeded, 43, 23, run.ID, req.CallID, fingerprint).
				WillReturnResult(sqlmock.NewResult(0, 1))
			first, err := s.capabilityMutation(t.Context(), run, req)
			if err != nil {
				t.Fatal(err)
			}
			if result := first.(capabilityMutationResult); result.DocumentID != 23 || result.VersionID != 43 ||
				(create && result.PreviousVersionID != nil) || (!create && (result.PreviousVersionID == nil || *result.PreviousVersionID != 42)) {
				t.Fatalf("initial result: %+v", result)
			}

			expectWorkspaceOwner(mock)
			read().WillReturnRows(mutationRows(kind, fingerprint, mutationSucceeded, previous, 43, version))
			replay := req
			if create {
				replay.Args = []byte(`{"title":"notes","content":"hello","parentFolderId":11}`)
			} else {
				replay.Args = []byte(`{"content":"hello","expectedVersionId":42,"documentId":23}`)
			}
			second, err := s.capabilityMutation(t.Context(), run, replay)
			if err != nil || second.(capabilityMutationResult).VersionID != 43 {
				t.Fatalf("replay %+v %v", second, err)
			}
			for _, conflict := range []agent.CapabilityRequest{
				{RunID: run.ID, CallID: req.CallID, Name: kind, Args: []byte(`{"content":"different"}`)},
				{RunID: run.ID, CallID: req.CallID, Name: map[bool]string{true: "update_document", false: "create_document"}[create], Args: req.Args},
			} {
				expectWorkspaceOwner(mock)
				read().WillReturnRows(mutationRows(kind, fingerprint, mutationSucceeded, previous, 43, version))
				if _, err := s.capabilityMutation(t.Context(), run, conflict); !errors.Is(err, mutationConflict) {
					t.Fatalf("conflict: %v", err)
				}
			}
			if len(objects.paths) != 1 {
				t.Fatalf("replay staged new objects: %v", objects.paths)
			}
		})
	}
}

func TestHarnessMutationReceiptDoesNotReplayWrite(t *testing.T) {
	for _, test := range []struct {
		name                     string
		status                   int
		version                  any
		exists, finalized, found bool
		wantStatus               string
	}{
		{name: "no receipt", found: false},
		{name: "final receipt", status: mutationSucceeded, version: 43, exists: true, found: true, wantStatus: "SUCCEEDED"},
		{name: "version committed before receipt finished", status: mutationPending, exists: true, finalized: true, found: true, wantStatus: "SUCCEEDED"},
		{name: "pending upload", status: mutationPending, exists: true, found: true, wantStatus: "INCOMPLETE"},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, mock := mockDB(t)
			s := Server{db: db}
			req := agent.CapabilityRequest{RunID: "run", CallID: "stable-call", Name: "update_document", Args: []byte(`{"documentId":23,"expectedVersionId":42,"content":"hello"}`)}
			fp, err := mutationFingerprint(req.Args)
			if err != nil {
				t.Fatal(err)
			}
			lookup := mock.ExpectQuery("FROM capability_mutation_record WHERE run_id=").WithArgs(req.RunID, req.CallID)
			if !test.exists {
				lookup.WillReturnError(sql.ErrNoRows)
			} else {
				lookup.WillReturnRows(mutationRows(req.Name, fp, test.status, 42, test.version, 2))
			}
			if test.status == mutationPending {
				version := mock.ExpectQuery("SELECT id,content_hash FROM document_version").WithArgs(int64(23), int64(2))
				if test.finalized {
					version.WillReturnRows(sqlmock.NewRows([]string{"id", "content_hash"}).AddRow(43, digestBytes([]byte("hello"))))
				} else {
					version.WillReturnError(sql.ErrNoRows)
				}
			}
			result, found, err := s.harnessMutationReceipt(t.Context(), req)
			if err != nil || found != test.found || result.Status != test.wantStatus {
				t.Fatalf("receipt=%+v found=%v err=%v", result, found, err)
			}
			if result.Status == "SUCCEEDED" {
				value := result.Data.(capabilityMutationResult)
				if value.DocumentID != 23 || value.VersionID != 43 || value.PreviousVersionID == nil || *value.PreviousVersionID != 42 {
					t.Fatalf("wrong original mutation result: %+v", value)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

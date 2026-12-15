package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/config"

	"github.com/DATA-DOG/go-sqlmock"
)

type memoryObjects struct {
	paths  map[string][]byte
	copies int
}

func (m *memoryObjects) Put(_ context.Context, bucket, path, _ string, content io.Reader, size int64) error {
	data, err := io.ReadAll(content)
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return io.ErrUnexpectedEOF
	}
	m.paths[bucket+"/"+path] = data
	return nil
}

func (m *memoryObjects) Open(_ context.Context, bucket, path string) (io.ReadCloser, error) {
	data, ok := m.paths[bucket+"/"+path]
	if !ok {
		return nil, errors.New("missing object")
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (m *memoryObjects) Copy(_ context.Context, bucket, source, target, _ string) error {
	m.copies++
	data, ok := m.paths[bucket+"/"+source]
	if !ok {
		return errors.New("missing staging object")
	}
	m.paths[bucket+"/"+target] = bytes.Clone(data)
	return nil
}

func (m *memoryObjects) Walk(_ context.Context, bucket, prefix string, visit func(string, time.Time) error) error {
	for key := range m.paths {
		if strings.HasPrefix(key, bucket+"/"+prefix) {
			if err := visit(strings.TrimPrefix(key, bucket+"/"), time.Unix(1, 0)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *memoryObjects) Remove(_ context.Context, bucket, path string) error {
	delete(m.paths, bucket+"/"+path)
	return nil
}

func mockDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		db.Close()
	})
	return db, mock
}

type testLock struct {
	key  string
	held bool
}

func (l *testLock) Acquire(_ context.Context, key string) (func(), error) {
	l.key, l.held = key, true
	return func() { l.held = false }, nil
}

func expectWorkspaceOwner(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("SELECT owner_user_id,status FROM workspace").WithArgs(int64(5)).
		WillReturnRows(sqlmock.NewRows([]string{"owner_user_id", "status"}).AddRow(7, 0))
}

func expectTreeTx(mock sqlmock.Sqlmock) {
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM workspace WHERE id=").WithArgs(int64(5)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(5))
}

func expectRoot(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT "+folderColumns+" FROM folder WHERE workspace_id=? AND id=?")).
		WithArgs(int64(5), int64(11)).
		WillReturnRows(sqlmock.NewRows(strings.Split(folderColumns, ",")).AddRow(11, "fld_root", 5, nil, "根目录", 1, 0, nil))
}

func documentRows(code, name string, status int, version, versionID any) *sqlmock.Rows {
	created := time.Date(2026, 12, 10, 12, 34, 56, 0, time.FixedZone("CST", 8*3600))
	return sqlmock.NewRows([]string{"id", "document_code", "workspace_id", "parent_id", "owner_user_id", "title", "file_name",
		"document_type", "status", "current_version_no", "index_input_revision", "deleted_at", "created_at", "updated_at", "version_id", "bucket_name", "storage_path"}).
		AddRow(23, code, 5, 11, 7, "notes", name, 0, status, version, 1, nil, created, created, versionID, "bucket", "v1")
}

func TestMultipartIdempotencyHTTP(t *testing.T) {
	db, mock := mockDB(t)
	_, cache := testRedis(t)
	u := user{ID: 7, Username: "owner", Status: "ACTIVE"}
	objects := &memoryObjects{paths: make(map[string][]byte)}
	lock := &testLock{}
	s := &Server{db: db, locks: lock, objects: objects, users: &testUsers{user: u}, sessions: redisSessions{cache},
		cfg: config.Config{JWTSecret: "key", MaxUploadBytes: 1 << 20, MinIOBucket: "bucket"}}
	now := time.Now()
	token, err := s.signToken(u, "ACCESS", "sid", now, now.Add(time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/v1/workspaces/5/documents"
	handler := s.Handler()
	send := func(key, contents, expected string) json.RawMessage {
		t.Helper()
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("file", "notes.md")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, contents); err != nil {
			t.Fatal(err)
		}
		if err := writer.WriteField("parentId", "11"); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", path, &body)
		r.Header.Set("Content-Type", writer.FormDataContentType())
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Idempotency-Key", key)
		_, data := request(t, handler, r, 200, expected)
		if lock.held {
			t.Fatal("tree transaction leaked lock")
		}
		return data
	}
	expectReuse := func() *sqlmock.ExpectedQuery {
		expectWorkspaceOwner(mock)
		expectTreeTx(mock)
		return mock.ExpectQuery("SELECT d.id,d.document_code,d.parent_id,d.file_name, COALESCE").
			WithArgs(int64(5), int64(7), "key")
	}
	expectReuse().WillReturnError(sql.ErrNoRows)
	expectRoot(mock)
	mock.ExpectQuery("SELECT EXISTS").WithArgs(int64(5), int64(11), "notes.md", int64(0)).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectExec("INSERT INTO document ").WithArgs(sqlmock.AnyArg(), int64(5), int64(11), int64(7), "notes", "notes.md", false, "key").
		WillReturnResult(sqlmock.NewResult(23, 1))
	mock.ExpectExec("INSERT INTO document_upload_task").WithArgs(sqlmock.AnyArg(), int64(23), int64(1), int64(7),
		sqlmock.AnyArg(), sqlmock.AnyArg(), "application/octet-stream", "bucket", int64(3), fmt.Sprintf("%x", sha256.Sum256([]byte("abc"))), "", "", "").
		WillReturnResult(sqlmock.NewResult(41, 1))
	mock.ExpectExec("INSERT INTO document_upload_outbox_event").WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(84, 1))
	mock.ExpectQuery(regexp.QuoteMeta(documentSelect + "d.workspace_id=? AND d.document_code=?")).
		WillReturnRows(documentRows("doc_notes", "notes.md", 0, nil, nil))
	mock.ExpectCommit()
	if got := send(" key ", "abc", "0000"); string(got) != `{"documentCode":"doc_notes"}` {
		t.Fatalf("unexpected upload result: %s", got)
	}
	if lock.key != "workspace:folder:tree:5" || len(objects.paths) != 1 {
		t.Fatalf("bad staging or lock: %+v, %v", lock, objects.paths)
	}

	addExisting := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "document_code", "parent_id", "file_name", "content_type", "content_hash"}).
			AddRow(23, "doc_notes", 11, "notes.md", "application/octet-stream", fmt.Sprintf("%x", sha256.Sum256([]byte("abc"))))
	}
	expectReuse().WillReturnRows(addExisting())
	mock.ExpectCommit()
	if got := send("key", "abc", "0000"); string(got) != `{"documentCode":"doc_notes"}` {
		t.Fatalf("idempotency response: %s", got)
	}
	expectReuse().WillReturnRows(addExisting())
	mock.ExpectRollback()
	send("key", "changed", "U400")
	expectWorkspaceOwner(mock)
	send("", "abc", "U400")
	if len(objects.paths) != 1 {
		t.Fatalf("duplicate staging objects were not cleaned up: %v", objects.paths)
	}

	expectWorkspaceOwner(mock)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(documentSelect+"d.workspace_id=? AND d.document_code=?")).
		WithArgs(int64(5), "doc_notes").WillReturnRows(documentRows("doc_notes", "notes.md", 2, int64(1), int64(42)))
	expectRoot(mock)
	mock.ExpectCommit()
	objects.paths["bucket/v1"] = []byte("# 正文")
	detail := httptest.NewRequest("GET", path+"/doc_notes", nil)
	detail.Header.Set("Authorization", "Bearer "+token)
	_, data := request(t, handler, detail, 200, "0000")
	if !strings.Contains(string(data), `"documentId":23`) || !strings.Contains(string(data), `"currentVersionId":42`) ||
		!strings.Contains(string(data), `"createdAt":"2026-12-10T12:34:56"`) || !strings.Contains(string(data), `"content":"# 正文"`) {
		t.Fatalf("document detail shape: %s", data)
	}
}

type indexHookFunc func(context.Context, *sql.Tx, DocumentIndexInput) error

func (f indexHookFunc) Register(ctx context.Context, tx *sql.Tx, input DocumentIndexInput) error {
	return f(ctx, tx, input)
}

func TestUploadWorkerVersionAndIndexTransaction(t *testing.T) {
	db, mock := mockDB(t)
	objects := &memoryObjects{paths: map[string][]byte{"bucket/staging": []byte("new"), "bucket/v1": []byte("original")}}
	hookError := errors.New("outbox insert failed")
	hookResult := hookError
	hookCalls := 0
	s := &Server{db: db, objects: objects, IndexHook: indexHookFunc(func(_ context.Context, tx *sql.Tx, input DocumentIndexInput) error {
		hookCalls++
		if tx == nil || input != (DocumentIndexInput{WorkspaceID: 5, DocumentID: 23, VersionID: 84, Revision: 2}) {
			t.Fatalf("bad hook input: %+v", input)
		}
		return hookResult
	})}

	expectTask := func(status int, owner any) {
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT document_id,version_no,created_by,bucket_name,target_path,content_type,").WithArgs("task").
			WillReturnRows(sqlmock.NewRows([]string{"document_id", "version_no", "created_by", "bucket_name", "target_path", "content_type",
				"content_hash", "staging_path", "content_size", "status", "retry_count", "execution_token"}).
				AddRow(23, 2, 7, "bucket", "v2", markdownType, "hash", "staging", 3, status, 0, owner))
	}
	expectMutation := func() {
		expectTask(1, "owner")
		mock.ExpectQuery("SELECT workspace_id,index_input_revision,current_version_no,status FROM document").WithArgs(int64(23)).
			WillReturnRows(sqlmock.NewRows([]string{"workspace_id", "index_input_revision", "current_version_no", "status"}).AddRow(5, 1, 1, 1))
		mock.ExpectExec("INSERT INTO document_version").WithArgs(int64(23), int64(2), "bucket", "v2", markdownType, int64(3), "hash", int64(7)).
			WillReturnResult(sqlmock.NewResult(84, 1))
		mock.ExpectExec("UPDATE document SET status=2,current_version_no=").WithArgs(int64(2), int64(23)).
			WillReturnResult(sqlmock.NewResult(0, 1))
	}
	expectTask(1, "owner")
	mock.ExpectCommit()
	if completed, err := s.executeUpload(t.Context(), "task", "other"); completed || err != nil || objects.copies != 0 {
		t.Fatalf("another worker used the running lease: completed=%t, err=%v", completed, err)
	}
	expectMutation()
	mock.ExpectRollback()
	if completed, err := s.executeUpload(t.Context(), "task", "owner"); completed || !errors.Is(err, hookError) {
		t.Fatalf("hook rollback failed: completed=%t, err=%v", completed, err)
	}
	hookResult = nil
	expectMutation()
	mock.ExpectExec("UPDATE document_upload_task SET status=2").WithArgs("task").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if completed, err := s.executeUpload(t.Context(), "task", "owner"); !completed || err != nil {
		t.Fatalf("version commit failed: completed=%t, err=%v", completed, err)
	}
	expectTask(2, nil)
	mock.ExpectCommit()
	if completed, err := s.executeUpload(t.Context(), "task", ""); !completed || err != nil {
		t.Fatalf("duplicate delivery: %t %v", completed, err)
	}
	if hookCalls != 2 || objects.copies != 2 || string(objects.paths["bucket/v1"]) != "original" || string(objects.paths["bucket/v2"]) != "new" {
		t.Fatalf("version storage or hook outcome: objects=%v copies=%d hooks=%d", objects.paths, objects.copies, hookCalls)
	}
}

func TestExpectedVersionConflict(t *testing.T) {
	db, mock := mockDB(t)
	doc := documentInfo{ID: new(int64(23)), VersionID: new(int64(84))}
	if err := checkVersion(t.Context(), db, doc, 84); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("SELECT EXISTS").WithArgs(int64(42), int64(23)).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	if err := checkVersion(t.Context(), db, doc, 42); !errors.Is(err, versionConflict) {
		t.Fatalf("old version: %v", err)
	}
	mock.ExpectQuery("SELECT EXISTS").WithArgs(int64(73), int64(23)).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	if err := checkVersion(t.Context(), db, doc, 73); !errors.Is(err, versionMissing) {
		t.Fatalf("unrelated version: %v", err)
	}
}

func TestUploadRetryAtomicallyRegistersNewEvent(t *testing.T) {
	db, mock := mockDB(t)
	s := &Server{db: db}
	query := "SELECT task_code,document_id,status,retry_count FROM document_upload_task"
	mock.ExpectBegin()
	mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"task_code", "document_id", "status", "retry_count"}).AddRow("task", 23, 3, 1))
	mock.ExpectExec("UPDATE document_upload_task SET status=0,next_retry_at=NULL").WithArgs("task").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO document_upload_outbox_event").WithArgs(sqlmock.AnyArg(), "task").WillReturnResult(sqlmock.NewResult(52, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectQuery(query).WillReturnError(sql.ErrNoRows)
	mock.ExpectCommit()
	if err := s.recoverUploads(t.Context()); err != nil {
		t.Fatal(err)
	}
}

package workspace

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/config"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestFolderAncestry(t *testing.T) {
	nodes := map[int64]folderInfo{
		1: {ID: 1, Root: true, Status: "ACTIVE"},
		2: {ID: 2, Parent: new(int64(1)), Status: "ACTIVE"},
		3: {ID: 3, Parent: new(int64(2)), Status: "ACTIVE"},
		4: {ID: 4, Parent: new(int64(4)), Status: "ACTIVE"},
		5: {ID: 5, Parent: new(int64(6)), Status: "ACTIVE"},
		6: {ID: 6, Parent: new(int64(1)), Status: "DELETED"},
		7: {ID: 7, Parent: new(int64(8)), Status: "ACTIVE"},
		8: {ID: 8, Parent: new(int64(7)), Status: "ACTIVE"},
	}
	lookup := func(id int64) (folderInfo, error) {
		node, ok := nodes[id]
		if !ok {
			return node, folderMissing
		}
		return node, nil
	}
	if node, err := walkFolder(3, 0, lookup); err != nil || node.ID != 3 {
		t.Fatalf("accessible node: %+v, %v", node, err)
	}
	for _, id := range []int64{2, 3} {
		_, err := walkFolder(id, 2, lookup)
		var failure apiError
		if !errors.As(err, &failure) || failure.Code != "R400" {
			t.Fatalf("cycle through %d allowed: %v", id, err)
		}
	}
	for _, id := range []int64{4, 5, 7, 99} {
		if _, err := walkFolder(id, 0, lookup); !errors.Is(err, folderMissing) {
			t.Fatalf("inaccessible folder %d: %v", id, err)
		}
	}
}

func TestRedisTreeLockExcludesConcurrentOwner(t *testing.T) {
	mem, cache := testRedis(t)
	lock := redisLock{cache}
	ctx := t.Context()
	const key = "workspace:folder:tree:42"
	const otherKey = "workspace:folder:tree:43"
	unlock, err := lock.Acquire(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	otherUnlock, err := lock.Acquire(ctx, otherKey)
	if err != nil {
		t.Fatal(err)
	}
	otherUnlock()
	fields, err := cache.HGetAll(ctx, key).Result()
	if err != nil || len(fields) != 1 {
		t.Fatalf("expected Redisson hash shape: %v %v", fields, err)
	}
	if mem.TTL(key) <= 0 {
		t.Fatal("lock has no lease")
	}

	waitCtx, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
	defer cancel()
	acquired := make(chan error, 1)
	go func() {
		release, err := lock.Acquire(waitCtx, key)
		if release != nil {
			release()
		}
		acquired <- err
	}()
	if err := <-acquired; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("competing owner did not wait: %v", err)
	}

	mem.FastForward(46 * time.Second)
	nextUnlock, err := lock.Acquire(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if !mem.Exists(key) {
		t.Fatal("expired owner removed newer lease")
	}
	nextUnlock()
	if mem.Exists(key) {
		t.Fatal("current owner failed to release lock")
	}
}

func TestWorkspaceLazilyCreatesRootHTTP(t *testing.T) {
	db, mock := mockDB(t)
	mem, cache := testRedis(t)
	u := user{ID: 7, Username: "owner", Status: "ACTIVE"}
	s := &Server{db: db, locks: redisLock{cache}, sessions: redisSessions{cache}, users: &testUsers{user: u}, cfg: config.Config{JWTSecret: "key"}}
	now := time.Now()
	token, err := s.signToken(u, "ACCESS", "sid", now, now.Add(time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	handler := s.Handler()
	get := func(path string) string {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		_, data := request(t, handler, r, 200, "0000")
		return string(data)
	}
	ownerQuery := "SELECT id FROM workspace WHERE owner_user_id="
	mock.ExpectQuery(ownerQuery).WithArgs(int64(7)).WillReturnError(sql.ErrNoRows)
	mock.ExpectBegin()
	mock.ExpectQuery(ownerQuery).WithArgs(int64(7)).WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("INSERT INTO workspace").WithArgs(sqlmock.AnyArg(), "owner 的个人资料库", int64(7)).
		WillReturnResult(sqlmock.NewResult(5, 1))
	rootQuery := regexp.QuoteMeta("SELECT " + folderColumns + " FROM folder WHERE root_workspace_id=?")
	mock.ExpectQuery(rootQuery).WithArgs(int64(5)).WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("INSERT INTO folder").WithArgs(sqlmock.AnyArg(), int64(5)).WillReturnResult(sqlmock.NewResult(11, 1))
	rootRows := func() *sqlmock.Rows {
		return sqlmock.NewRows(strings.Split(folderColumns, ",")).AddRow(11, "fld_root", 5, nil, "根目录", 1, 0, nil)
	}
	mock.ExpectQuery(rootQuery).WithArgs(int64(5)).WillReturnRows(rootRows())
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT id,workspace_code,workspace_name,is_default,status,owner_user_id,description FROM workspace").
		WithArgs(int64(7)).WillReturnRows(sqlmock.NewRows([]string{"id", "workspace_code", "workspace_name", "is_default", "status", "owner_user_id", "description"}).
		AddRow(5, "ws_owner", "owner 的个人资料库", true, 0, 7, nil))
	if data := get("/api/v1/workspaces/my"); !strings.Contains(data, `"workspaceId":5`) || !strings.Contains(data, `"isDefault":true`) {
		t.Fatalf("workspace contract: %s", data)
	}
	if mem.Exists("workspace:personal:create:7") {
		t.Fatal("personal workspace lock was not released")
	}
	expectWorkspaceOwner(mock)
	expectTreeTx(mock)
	mock.ExpectQuery(rootQuery).WithArgs(int64(5)).WillReturnRows(rootRows())
	mock.ExpectCommit()
	if data := get("/api/v1/workspaces/5/folders/root"); !strings.Contains(data, `"folderId":11`) ||
		!strings.Contains(data, `"root":true`) || !strings.Contains(data, `"parentId":null`) {
		t.Fatalf("root contract: %s", data)
	}
}

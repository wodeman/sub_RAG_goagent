package workspace

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/config"
	"github.com/wodeman/sub_RAG_goagent/internal/rag"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/redis/go-redis/v9"
)

type Server struct {
	cfg      config.Config
	db       *sql.DB
	redis    *redis.Client
	objects  ObjectStore
	locks    Lock
	sessions SessionStore
	users    UserRepository
	// Configure this before starting the HTTP server or upload worker.
	IndexHook IndexHook
	Retrieval *rag.RetrievalService
	agent     *agent.Service
}

type Lock interface {
	Acquire(context.Context, string) (release func(), err error)
}

type SessionStore interface {
	Revoked(context.Context, string) (bool, error)
	Revoke(context.Context, string, time.Duration) error
}

func Open(ctx context.Context, cfg config.Config) (*Server, error) {
	options, err := mysql.ParseDSN(cfg.MySQLDSN)
	if err != nil {
		return nil, fmt.Errorf("invalid MySQL DSN: %w", err)
	}
	options.ParseTime = true
	connector, err := mysql.NewConnector(options)
	if err != nil {
		return nil, fmt.Errorf("MySQL configuration: %w", err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(10)
	cache := redis.NewClient(&redis.Options{Addr: cfg.RedisAddr, Password: cfg.RedisPassword})
	server := &Server{cfg: cfg, db: db, redis: cache, locks: redisLock{cache}, sessions: redisSessions{cache}, users: mysqlUsers{db}}
	if err := server.checkServices(ctx); err != nil {
		server.Close()
		return nil, err
	}
	return server, nil
}

func (s *Server) checkServices(ctx context.Context) error {
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("MySQL: %w", err)
	}
	if err := s.redis.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("Redis: %w", err)
	}
	objects, err := minio.New(s.cfg.MinIOEndpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(s.cfg.MinIOAccessKey, s.cfg.MinIOSecretKey, ""),
		Secure: s.cfg.MinIOTLS,
	})
	if err != nil {
		return err
	}
	exists, err := objects.BucketExists(ctx, s.cfg.MinIOBucket)
	if err != nil {
		return fmt.Errorf("MinIO: %w", err)
	}
	if !exists {
		if err := objects.MakeBucket(ctx, s.cfg.MinIOBucket, minio.MakeBucketOptions{}); err != nil &&
			minio.ToErrorResponse(err).Code != "BucketAlreadyOwnedByYou" {
			return fmt.Errorf("MinIO bucket: %w", err)
		}
	}
	s.objects = minioStore{objects}
	return nil
}

func (s *Server) Close() { s.redis.Close(); s.db.Close() }

type apiError struct {
	Code string
	Info string
}

func (e apiError) Error() string { return e.Code + " " + e.Info }

var (
	invalid        = apiError{"U400", "请求参数不合法"}
	emptyRequest   = apiError{"U400", "请求参数不能为空"}
	unauthorized   = apiError{"U401", "登录状态已失效，请重新登录"}
	folderMissing  = apiError{"R404", "文件夹不存在"}
	rootImmutable  = apiError{"R403", "根目录不能重命名、移动或删除"}
	docMissing     = apiError{"D404", "文档不存在"}
	docUnavailable = apiError{"D403", "文档当前不可用"}
	docNameTaken   = apiError{"D409", "同级目录已存在同名文档"}
	storageError   = apiError{"D500", "文档内容保存失败"}
)

type envelope struct {
	Code string `json:"code"`
	Info string `json:"info"`
	Data any    `json:"data"`
}

func respond(w http.ResponseWriter, status int, data any, err error) {
	result := envelope{"0000", "success", data}
	if err != nil {
		var business apiError
		if !errors.As(err, &business) {
			slog.Error("request failed", "error", err)
			business = apiError{"9999", "系统繁忙，请稍后重试"}
		}
		result = envelope{business.Code, business.Info, nil}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(result); err != nil {
		slog.Debug("write response", "error", err)
	}
}

type endpoint func(http.ResponseWriter, *http.Request, int64, int64) (any, error)

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	if s.agent == nil {
		s.ConfigureAgent()
	}
	s.registerAgentRoutes(mux)
	if s.Retrieval != nil {
		s.Retrieval.RegisterEvaluationRoutes(mux, s.cfg.EvaluationToken)
		mux.HandleFunc("GET /metrics", s.Retrieval.ServeMetrics)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		respond(w, http.StatusOK, true, nil)
	})
	s.route(mux, "POST /api/v1/users/register", false, s.register)
	s.route(mux, "POST /api/v1/users/login", false, s.login)
	s.route(mux, "POST /api/v1/users/refresh", false, s.refresh)
	s.route(mux, "POST /api/v1/users/logout", false, s.logout)
	s.route(mux, "GET /api/v1/users/me", true, s.me)
	s.route(mux, "GET /api/v1/workspaces/my", true, s.myWorkspaces)
	const base = " /api/v1/workspaces/{workspaceId}"
	s.route(mux, "GET"+base+"/folders/root", true, s.rootFolder)
	s.route(mux, "GET"+base+"/folders/{folderId}/children", true, s.folderChildren)
	s.route(mux, "POST"+base+"/folders", true, s.changeFolder("create"))
	s.route(mux, "PATCH"+base+"/folders/{folderId}/name", true, s.changeFolder("rename"))
	s.route(mux, "PATCH"+base+"/folders/{folderId}/parent", true, s.changeFolder("move"))
	s.route(mux, "DELETE"+base+"/folders/{folderId}", true, s.changeFolder("delete"))
	s.route(mux, "POST"+base+"/folders/{folderId}/restore", true, s.changeFolder("restore"))
	s.route(mux, "GET"+base+"/documents", true, s.listDocuments)
	s.route(mux, "POST"+base+"/documents", true, s.upload)
	s.route(mux, "POST"+base+"/documents/markdown", true, s.createMarkdown)
	s.route(mux, "GET"+base+"/documents/{documentCode}", true, s.documentDetail)
	s.route(mux, "PUT"+base+"/documents/{documentCode}/content", true, s.editMarkdown)
	s.route(mux, "PATCH"+base+"/documents/{documentCode}/name", true, s.changeDocument("rename"))
	s.route(mux, "PATCH"+base+"/documents/{documentCode}/parent", true, s.changeDocument("move"))
	s.route(mux, "DELETE"+base+"/documents/{documentCode}", true, s.changeDocument("delete"))
	s.route(mux, "POST"+base+"/documents/{documentCode}/restore", true, s.changeDocument("restore"))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if failure := recover(); failure != nil {
				respond(w, http.StatusInternalServerError, nil, fmt.Errorf("HTTP panic: %v", failure))
			}
		}()
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) route(mux *http.ServeMux, pattern string, auth bool, action endpoint) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		var userID, workspaceID int64
		if auth {
			claims, err := s.authenticate(r)
			if err != nil {
				if !errors.Is(err, unauthorized) {
					slog.Error("authentication backend failed", "error", err)
				}
				respond(w, http.StatusUnauthorized, nil, unauthorized)
				return
			}
			userID = claims.userID()
		}
		if raw := r.PathValue("workspaceId"); raw != "" {
			var err error
			workspaceID, err = positiveID(raw)
			if err == nil {
				err = s.assertOwner(r.Context(), workspaceID, userID)
			}
			if err != nil {
				respond(w, http.StatusOK, nil, err)
				return
			}
		}
		result, err := action(w, r, userID, workspaceID)
		respond(w, http.StatusOK, result, err)
	})
}

func readData[T any](w http.ResponseWriter, r *http.Request, limit int64) (T, error) {
	var body struct {
		Data *T `json:"data"`
	}
	var zero T
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&body); err != nil {
		return zero, invalid
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return zero, invalid
	}
	if body.Data == nil {
		return zero, emptyRequest
	}
	return *body.Data, nil
}

func positiveID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, invalid
	}
	return id, nil
}

func code(prefix string) string {
	id := uuid.New()
	return prefix + hex.EncodeToString(id[:])
}

func resourceCode(prefix string) string { return prefix + code("")[:12] }

func duplicate(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

type scanner interface{ Scan(...any) error }

type queries interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func transaction(ctx context.Context, db *sql.DB, action func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := action(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type redisLock struct{ client *redis.Client }

// Redisson uses a hash field per owner. Publish its unlock signal for Java waiters.
func (l redisLock) Acquire(ctx context.Context, key string) (func(), error) {
	value := "go:" + code("")
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	retry := time.NewTicker(40 * time.Millisecond)
	defer retry.Stop()
	for {
		locked, err := l.client.Eval(ctx, `if redis.call('exists', KEYS[1]) == 0 then
    redis.call('hset', KEYS[1], ARGV[1], 1); redis.call('pexpire', KEYS[1], 45000); return 1
   end; return 0`, []string{key}, value).Int()
		if err != nil {
			return nil, err
		}
		if locked == 1 {
			return func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				err := l.client.Eval(cleanup, `if redis.call('hexists', KEYS[1], ARGV[1]) == 1 then
     redis.call('del', KEYS[1]); redis.call('publish', KEYS[2], 0)
    end; return 0`, []string{key, "redisson_lock__channel:{" + key + "}"}, value).Err()
				if err != nil {
					slog.Warn("release lock", "key", key, "error", err)
				}
			}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("timed out waiting for %s", key)
		case <-retry.C:
		}
	}
}

func (s *Server) treeTransaction(ctx context.Context, workspaceID int64, action func(context.Context, *sql.Tx) error) error {
	unlock, err := s.locks.Acquire(ctx, "workspace:folder:tree:"+strconv.FormatInt(workspaceID, 10))
	if err != nil {
		return err
	}
	defer unlock()
	txCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return transaction(txCtx, s.db, func(tx *sql.Tx) error {
		var id int64
		if err := tx.QueryRowContext(txCtx, "SELECT id FROM workspace WHERE id=? FOR UPDATE", workspaceID).Scan(&id); err != nil {
			return err
		}
		return action(txCtx, tx)
	})
}

type localTime struct{ time.Time }

func sqlTime(value sql.NullTime) *localTime {
	if !value.Valid {
		return nil
	}
	return &localTime{value.Time}
}

func (t localTime) MarshalJSON() ([]byte, error) {
	return json.Marshal(t.Format("2006-01-02T15:04:05"))
}

func label(values []string, status int) string {
	if status < 0 || status >= len(values) {
		return "UNKNOWN"
	}
	return values[status]
}

func ConfigPath() string {
	if path := strings.TrimSpace(os.Getenv("HEX_WORKSPACE_CONFIG")); path != "" {
		return path
	}
	return "config.yaml"
}

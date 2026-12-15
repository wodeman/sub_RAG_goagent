package rag

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
)

type Artifacts interface {
	Open(context.Context, string, string) (io.ReadCloser, error)
	Put(context.Context, string, string, string, io.Reader, int64) error
	Remove(context.Context, string, string) error
}

type Service struct {
	DB             *sql.DB
	Objects        Artifacts
	Vectors        VectorStore
	Embedder       Embedder
	Config         EmbeddingConfig
	Bucket         string
	MaxSourceBytes int64
	metrics        indexMetrics
}

type source struct {
	name, title, code, bucket, key, contentType, checksum string
}

func (s *Service) loadSource(ctx context.Context, j job) (source, error) {
	var src source
	err := s.DB.QueryRowContext(ctx, `SELECT d.file_name,d.title,d.document_code,v.bucket_name,v.storage_path,v.content_type,v.content_hash
		FROM document d JOIN document_version v ON v.document_id=d.id AND v.version_no=d.current_version_no
		WHERE d.id=? AND d.workspace_id=? AND d.current_version_no=? AND d.index_input_revision=?`,
		j.Document, j.Workspace, j.Version, j.Revision).Scan(&src.name, &src.title, &src.code, &src.bucket, &src.key, &src.contentType, &src.checksum)
	if errors.Is(err, sql.ErrNoRows) {
		err = errStaleInput
	}
	return src, err
}

func (s *Service) RunJob(ctx context.Context, code string) error {
	claim, stop := context.WithTimeout(ctx, 5*time.Second)
	j, err := s.claimJob(claim, code)
	stop()
	if errors.Is(err, errLeaseLost) {
		return nil
	} // duplicate delivery or terminal job
	if err != nil {
		return err
	}

	gen := newID("")
	workErr, renewErr := withHeartbeat(ctx, 30*time.Second, func(lease context.Context) error {
		return s.renew(lease, j)
	}, func(lease context.Context) error {
		return s.build(lease, j, gen)
	})
	if workErr == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	} // leave the delivery and lease recoverable
	if !errors.Is(workErr, errStaleInput) {
		slog.Warn("index attempt failed", "job", j.Code, "generation", gen, "error", workErr, "renewal_error", renewErr)
	}
	finish, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if errors.Is(workErr, errStaleInput) {
		_, err := s.DB.ExecContext(finish, `UPDATE knowledge_index_job
			SET status=4,worker_token=NULL,running_lease_until=NULL,next_retry_at=NULL,
				failure_reason='document index input superseded',updated_at=UTC_TIMESTAMP()
			WHERE job_code=? AND `+liveJob, j.Code, j.Token)
		return err
	}
	if _, err := s.DB.ExecContext(finish, `UPDATE knowledge_index_generation g
		JOIN knowledge_index_job j ON j.id=g.job_id
		SET g.status=2,g.updated_at=UTC_TIMESTAMP() WHERE g.generation_id=? AND g.status=0
		AND g.worker_token=? AND j.status=1 AND j.worker_token=g.worker_token AND j.running_lease_until>UTC_TIMESTAMP()`, gen, j.Token); err != nil {
		return err
	}
	reason := workErr.Error()
	if renewErr != nil {
		reason = renewErr.Error()
	}
	err = s.failJob(finish, j.Code, j.Token, reason, false)
	if errors.Is(err, errLeaseLost) {
		return nil
	} // expiry or takeover owns recovery
	return err
}

func (s *Service) build(ctx context.Context, j job, generation string) error {
	src, err := s.loadSource(ctx, j)
	if err != nil {
		return err
	}
	blocks, err := s.parsed(ctx, j, src)
	if err != nil {
		return err
	}
	cfg, err := s.initializeConfig(ctx)
	if err != nil {
		return err
	}
	key := chunkKey(generation)
	if err := changed(s.DB.ExecContext(ctx, `INSERT INTO knowledge_index_generation
		(generation_id,job_id,workspace_id,document_id,version_no,index_input_revision,embedding_config_id,
		 chunking_config_hash,chunk_artifact_key,status,worker_token,created_at,updated_at)
		SELECT ?,id,workspace_id,document_id,version_no,index_input_revision,?,?,?,0,worker_token,UTC_TIMESTAMP(),UTC_TIMESTAMP()
		FROM knowledge_index_job WHERE id=? AND `+liveJob, generation, cfg.ID, chunkConfig, key, j.ID, j.Token)); err != nil {
		return err
	}

	chunks, err := (StructureAwareChunker{}).Chunk(ctx, generation, j.Document, j.Version, blocks)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(chunks)
	if err != nil {
		return err
	}
	digest := checksum(payload)
	if err := s.put(ctx, key, payload); err != nil {
		return err
	}
	chunks, err = s.ReadChunks(ctx, key, digest, len(chunks))
	if err != nil {
		return err
	}
	if err := changed(s.DB.ExecContext(ctx, `UPDATE knowledge_index_generation g JOIN knowledge_index_job j ON j.id=g.job_id
		SET g.chunk_artifact_checksum=?,g.chunk_count=?,g.updated_at=UTC_TIMESTAMP()
		WHERE g.generation_id=? AND g.status=0 AND g.worker_token=? AND j.status=1
		AND j.worker_token=g.worker_token AND j.running_lease_until>UTC_TIMESTAMP()`, digest, len(chunks), generation, j.Token)); err != nil {
		return err
	}

	if err := s.Vectors.Ensure(ctx, cfg); err != nil {
		return err
	}
	ids := make([]string, 0, len(chunks))
	const embeddingBatch = 10
	for start := 0; start < len(chunks); start += embeddingBatch {
		batch := chunks[start:min(start+embeddingBatch, len(chunks))]
		texts := make([]string, len(batch))
		for i, c := range batch {
			if c.GenerationID != generation || c.DocumentID != j.Document || c.VersionNo != j.Version || c.ChunkNo != start+i {
				return errors.New("chunk metadata does not match its generation")
			}
			texts[i] = "标题：" + src.title + "\n路径：" + strings.Join(c.HeadingPath, " / ") + "\n正文：" + c.Text
		}
		vectors, err := s.embed(ctx, cfg, texts)
		if err != nil {
			return err
		}
		points := make([]VectorPoint, len(batch))
		for i, c := range batch {
			id := PointID(generation, c.ChunkNo)
			ids = append(ids, id)
			points[i] = VectorPoint{ID: id, Vector: vectors[i], Payload: PointPayload{
				WorkspaceID: j.Workspace, DocumentID: j.Document, VersionNo: j.Version, Revision: j.Revision,
				GenerationID: generation, ChunkNo: c.ChunkNo, DocumentCode: src.code, HeadingPath: c.HeadingPath,
				Body: c.Text, PageStart: c.PageStart, PageEnd: c.PageEnd, ContentHash: c.ContentHash, EmbeddingConfigID: cfg.ID,
			}}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.Vectors.Upsert(ctx, cfg.Collection, points); err != nil {
			return err
		}
	}
	if err := s.Vectors.Verify(ctx, cfg.Collection, generation, ids); err != nil {
		return err
	}
	if err := changed(s.DB.ExecContext(ctx, `UPDATE knowledge_index_generation g JOIN knowledge_index_job j ON j.id=g.job_id
		SET g.status=1,g.updated_at=UTC_TIMESTAMP() WHERE g.generation_id=? AND g.status=0 AND g.worker_token=?
		AND j.status=1 AND j.worker_token=g.worker_token AND j.running_lease_until>UTC_TIMESTAMP()`, generation, j.Token)); err != nil {
		return err
	}
	return s.publish(ctx, j, generation)
}

func (s *Service) publish(ctx context.Context, j job, generation string) error {
	return transact(ctx, s.DB, func(tx *sql.Tx) error {
		var status int
		var jobID, workspace, document, version, revision int64
		var configID sql.NullInt64
		var token sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT status,job_id,workspace_id,document_id,version_no,index_input_revision,
			embedding_config_id,worker_token FROM knowledge_index_generation WHERE generation_id=? FOR UPDATE`, generation).
			Scan(&status, &jobID, &workspace, &document, &version, &revision, &configID, &token); err != nil {
			return err
		}
		if status != 1 || !configID.Valid || token.String != j.Token || jobID != j.ID ||
			workspace != j.Workspace || document != j.Document || version != j.Version || revision != j.Revision {
			return errors.New("generation is not ready or job identity does not match")
		}

		var currentWorkspace int64
		var currentVersion sql.NullInt64
		var currentRevision int64
		err := tx.QueryRowContext(ctx, `SELECT workspace_id,current_version_no,index_input_revision FROM document
			WHERE id=? FOR UPDATE`, document).Scan(&currentWorkspace, &currentVersion, &currentRevision)
		if errors.Is(err, sql.ErrNoRows) {
			return errStaleInput
		}
		if err != nil {
			return err
		}
		if currentWorkspace != workspace || !currentVersion.Valid || currentVersion.Int64 != version || currentRevision != revision {
			return errStaleInput
		}
		var serving int64
		if err := tx.QueryRowContext(ctx, `SELECT embedding_config_id FROM knowledge_serving_vector_space WHERE id=1 FOR SHARE`).Scan(&serving); err != nil {
			return err
		}
		if serving != configID.Int64 {
			return errors.New("serving embedding config changed")
		}

		var lockedJob int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM knowledge_index_job WHERE id=? FOR UPDATE`, j.ID).Scan(&lockedJob); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO knowledge_index_state (document_id,active_generation_id,updated_at)
			VALUES (?,?,UTC_TIMESTAMP()) ON DUPLICATE KEY UPDATE active_generation_id=?,updated_at=UTC_TIMESTAMP()`,
			document, generation, generation); err != nil {
			return err
		}
		// The final CAS validates live ownership using MySQL time. A failed CAS
		// rolls back the active pointer together with the job change.
		return changed(tx.ExecContext(ctx, `UPDATE knowledge_index_job
			SET status=2,running_lease_until=NULL,next_retry_at=NULL,failure_reason=NULL,updated_at=UTC_TIMESTAMP()
			WHERE id=? AND job_code=? AND workspace_id=? AND document_id=? AND version_no=? AND index_input_revision=?
			AND `+liveJob, j.ID, j.Code, workspace, document, version, revision, j.Token))
	})
}

func (s *Service) initializeConfig(ctx context.Context) (EmbeddingConfig, error) {
	cfg := s.Config
	if cfg.Dimension <= 0 {
		return cfg, errors.New("invalid embedding dimension")
	}
	hash := cfg.Hash()
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO knowledge_embedding_config
		(config_hash,provider,model,dimension,distance,collection_name,created_at) VALUES (?,?,?,?,?,?,UTC_TIMESTAMP())
		ON DUPLICATE KEY UPDATE id=id`, hash, cfg.Provider, cfg.Model, cfg.Dimension, cfg.Distance, cfg.Collection); err != nil {
		return cfg, err
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO knowledge_serving_vector_space (id,embedding_config_id,updated_at)
		SELECT 1,id,UTC_TIMESTAMP() FROM knowledge_embedding_config WHERE config_hash=?
		ON DUPLICATE KEY UPDATE embedding_config_id=knowledge_serving_vector_space.embedding_config_id`, hash); err != nil {
		return cfg, err
	}
	active, err := s.ServingConfig(ctx)
	if err != nil {
		return cfg, err
	}
	if active.Hash() != hash {
		return cfg, errors.New("configured embedding space differs from active serving config")
	}
	return active, nil
}

func (s *Service) ServingConfig(ctx context.Context) (EmbeddingConfig, error) {
	return servingConfig(ctx, s.DB)
}

func servingConfig(ctx context.Context, q retrievalQueryer) (EmbeddingConfig, error) {
	var cfg EmbeddingConfig
	var stored string
	err := q.QueryRowContext(ctx, `SELECT c.id,c.provider,c.model,c.dimension,c.distance,c.collection_name,c.config_hash
		FROM knowledge_serving_vector_space s JOIN knowledge_embedding_config c ON c.id=s.embedding_config_id WHERE s.id=1`).
		Scan(&cfg.ID, &cfg.Provider, &cfg.Model, &cfg.Dimension, &cfg.Distance, &cfg.Collection, &stored)
	if err == nil && cfg.Hash() != stored {
		err = errors.New("serving embedding config hash mismatch")
	}
	return cfg, err
}

type parseArtifact struct {
	SchemaVersion string  `json:"schemaVersion"`
	ParserVersion string  `json:"parserVersion"`
	Blocks        []Block `json:"contentBlocks"`
}

func (s *Service) parsed(ctx context.Context, j job, src source) ([]Block, error) {
	sourceHash := strings.ToLower(src.checksum)
	const find = `SELECT artifact_key,artifact_checksum FROM knowledge_parse_artifact
		WHERE document_id=? AND version_no=? AND source_checksum=? AND parser_version=? AND schema_version=? AND status=1`
	var key, digest sql.NullString
	err := s.DB.QueryRowContext(ctx, find, j.Document, j.Version, sourceHash, parserVersion, parseSchema).Scan(&key, &digest)
	if err == nil {
		var artifact parseArtifact
		if err := s.readArtifact(ctx, key.String, digest.String, &artifact); err != nil {
			return nil, err
		}
		if artifact.SchemaVersion != parseSchema || artifact.ParserVersion != parserVersion {
			return nil, errors.New("parse artifact identity mismatch")
		}
		return artifact.Blocks, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	data, err := s.read(ctx, src.bucket, src.key, s.MaxSourceBytes)
	if err != nil {
		return nil, err
	}
	if checksum(data) != sourceHash {
		return nil, errors.New("source checksum mismatch")
	}
	blocks, err := Parse(ctx, src.name, src.contentType, data)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(parseArtifact{SchemaVersion: parseSchema, ParserVersion: parserVersion, Blocks: blocks})
	if err != nil {
		return nil, err
	}
	digestValue := checksum(payload)
	artifactKey := fmt.Sprintf("knowledge/parsed/%d/%d/%s/%s.json", j.Document, j.Version, parserVersion, sourceHash)
	if err := s.put(ctx, artifactKey, payload); err != nil {
		return nil, err
	}
	var stored parseArtifact
	if err := s.readArtifact(ctx, artifactKey, digestValue, &stored); err != nil {
		return nil, err
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO knowledge_parse_artifact
		(document_id,version_no,source_checksum,parser_version,schema_version,artifact_key,artifact_checksum,status,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,1,UTC_TIMESTAMP(),UTC_TIMESTAMP()) ON DUPLICATE KEY UPDATE
		artifact_key=?,artifact_checksum=?,status=1,updated_at=UTC_TIMESTAMP()`,
		j.Document, j.Version, sourceHash, parserVersion, parseSchema, artifactKey, digestValue, artifactKey, digestValue)
	return stored.Blocks, err
}

func chunkKey(generation string) string { return "knowledge/chunks/" + generation + ".json" }

func (s *Service) ReadChunks(ctx context.Context, key, digest string, count int) ([]Chunk, error) {
	var chunks []Chunk
	if err := s.readArtifact(ctx, key, digest, &chunks); err != nil {
		return nil, err
	}
	if chunks == nil || len(chunks) != count {
		return nil, errors.New("chunk artifact count mismatch")
	}
	return chunks, nil
}

func (s *Service) readArtifact(ctx context.Context, key, digest string, result any) error {
	if key == "" || digest == "" {
		return errors.New("missing artifact metadata")
	}
	payload, err := s.read(ctx, s.Bucket, key, max(64<<20, s.MaxSourceBytes*8))
	if err != nil {
		return err
	}
	if !strings.EqualFold(checksum(payload), digest) {
		return errors.New("artifact checksum mismatch")
	}
	return json.Unmarshal(payload, result)
}

func (s *Service) put(ctx context.Context, key string, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Objects.Put(ctx, s.Bucket, key, "application/json", bytes.NewReader(payload), int64(len(payload)))
}

func (s *Service) read(ctx context.Context, bucket, key string, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = 64 << 20
	}
	reader, err := s.Objects.Open(ctx, bucket, key)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(contextReader{ctx, reader}, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = errors.New("index source or artifact exceeds byte limit")
	}
	return data, err
}

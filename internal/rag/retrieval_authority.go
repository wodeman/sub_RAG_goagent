package rag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

type mysqlRetrievalAuthority struct{ index *Service }

type retrievalQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func workspaceOwner(ctx context.Context, q retrievalQueryer, workspaceID int64) (int64, error) {
	var owner int64
	err := q.QueryRowContext(ctx, "SELECT owner_user_id FROM workspace WHERE id=? AND status=0", workspaceID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && owner <= 0) {
		return 0, ErrRetrievalForbidden
	}
	return owner, err
}

func (a mysqlRetrievalAuthority) owner(ctx context.Context, workspaceID int64) (int64, error) {
	return workspaceOwner(ctx, a.index.DB, workspaceID)
}

type documentFilter struct {
	ids                []int64
	codes              []string
	activeOnly         bool
	allowUninitialized bool
}

func byCandidates(candidates []candidate) documentFilter {
	f := documentFilter{}
	seen := map[int64]bool{}
	for _, c := range candidates {
		id := c.Payload.DocumentID
		if id > 0 && !seen[id] {
			seen[id] = true
			f.ids = append(f.ids, id)
		}
	}
	return f
}

type documentState struct {
	id, parentID, revision                                                                                                 int64
	code, title                                                                                                            string
	status                                                                                                                 int
	versionNo, versionID                                                                                                   sql.NullInt64
	generation, artifactKey, artifactChecksum                                                                              sql.NullString
	generationStatus, generationWorkspace, generationDocument, generationVersion, generationRevision, configID, chunkCount sql.NullInt64
	workspaceID                                                                                                            int64
	folderActive                                                                                                           bool
}

func (d documentState) reason(configID int64) string {
	switch {
	case d.status != 2 || !d.versionNo.Valid:
		return "DOCUMENT_NOT_ACTIVE"
	case !d.generation.Valid || d.generation.String == "":
		return "ACTIVE_GENERATION_MISSING"
	case !d.generationStatus.Valid || d.generationStatus.Int64 != 1:
		return "GENERATION_NOT_READY"
	case d.generationWorkspace.Int64 != d.workspaceID || d.generationDocument.Int64 != d.id ||
		d.generationVersion.Int64 != d.versionNo.Int64 || d.generationRevision.Int64 != d.revision ||
		!d.configID.Valid || d.configID.Int64 != configID || !d.versionID.Valid || d.versionID.Int64 <= 0 ||
		!d.folderActive || !d.chunkCount.Valid || d.chunkCount.Int64 < 0 || !d.artifactKey.Valid || d.artifactKey.String == "" ||
		!d.artifactChecksum.Valid || d.artifactChecksum.String == "":
		return "GENERATION_IDENTITY_MISMATCH"
	default:
		return "ACTIVE_GENERATION_READY"
	}
}

func (d documentState) ready(configID int64) bool {
	return d.reason(configID) == "ACTIVE_GENERATION_READY"
}

func placeholders(count int) string { return strings.Repeat("?,", count-1) + "?" }

func (a mysqlRetrievalAuthority) state(ctx context.Context, workspaceID, userID int64, filter documentFilter) (EmbeddingConfig, map[int64]documentState, error) {
	var cfg EmbeddingConfig
	// Each pass sees workspace, serving configuration, documents and folders at one MySQL snapshot.
	tx, err := a.index.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return cfg, nil, err
	}
	defer tx.Rollback()
	owner, err := workspaceOwner(ctx, tx, workspaceID)
	if err != nil {
		return cfg, nil, err
	}
	if userID != 0 && owner != userID {
		return cfg, nil, ErrRetrievalForbidden
	}
	cfg, err = servingConfig(ctx, tx)
	if err != nil && !(filter.allowUninitialized && errors.Is(err, sql.ErrNoRows)) {
		return cfg, nil, err
	}
	documents, err := readDocumentStates(ctx, tx, workspaceID, filter)
	if err != nil {
		return cfg, nil, err
	}
	return cfg, documents, tx.Commit()
}

func readDocumentStates(ctx context.Context, q retrievalQueryer, workspaceID int64, filter documentFilter) (map[int64]documentState, error) {
	documents := map[int64]documentState{}
	if !filter.activeOnly && len(filter.ids) == 0 && len(filter.codes) == 0 {
		return documents, nil
	}
	query := `SELECT d.id,d.document_code,d.title,d.parent_id,d.status,d.current_version_no,d.index_input_revision,v.id,
		s.active_generation_id,g.status,g.workspace_id,g.document_id,g.version_no,g.index_input_revision,g.embedding_config_id,
		g.chunk_count,g.chunk_artifact_key,g.chunk_artifact_checksum
		FROM document d
		LEFT JOIN document_version v ON v.document_id=d.id AND v.version_no=d.current_version_no
		LEFT JOIN knowledge_index_state s ON s.document_id=d.id
		LEFT JOIN knowledge_index_generation g ON g.generation_id=s.active_generation_id
		WHERE d.workspace_id=?`
	args := []any{workspaceID}
	switch {
	case filter.activeOnly:
		query += " AND d.status=2 AND s.active_generation_id IS NOT NULL"
	case len(filter.ids) != 0:
		query += " AND d.id IN (" + placeholders(len(filter.ids)) + ")"
		for _, id := range filter.ids {
			args = append(args, id)
		}
	default:
		query += " AND d.document_code IN (" + placeholders(len(filter.codes)) + ")"
		for _, code := range filter.codes {
			args = append(args, code)
		}
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		d := documentState{workspaceID: workspaceID}
		if err := rows.Scan(&d.id, &d.code, &d.title, &d.parentID, &d.status, &d.versionNo, &d.revision, &d.versionID,
			&d.generation, &d.generationStatus, &d.generationWorkspace, &d.generationDocument, &d.generationVersion,
			&d.generationRevision, &d.configID, &d.chunkCount, &d.artifactKey, &d.artifactChecksum); err != nil {
			return nil, err
		}
		documents[d.id] = d
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(documents) == 0 {
		return documents, nil
	}
	folders, err := readActiveFolders(ctx, q, workspaceID)
	if err != nil {
		return nil, err
	}
	for id, d := range documents {
		d.folderActive = folderChainActive(d.parentID, folders)
		documents[id] = d
	}
	return documents, nil
}

type retrievalFolder struct {
	parent sql.NullInt64
	root   bool
}

func readActiveFolders(ctx context.Context, q retrievalQueryer, workspaceID int64) (map[int64]retrievalFolder, error) {
	rows, err := q.QueryContext(ctx, "SELECT id,parent_id,is_root FROM folder WHERE workspace_id=? AND status=0", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	folders := map[int64]retrievalFolder{}
	for rows.Next() {
		var id int64
		var folder retrievalFolder
		if err := rows.Scan(&id, &folder.parent, &folder.root); err != nil {
			return nil, err
		}
		folders[id] = folder
	}
	return folders, rows.Err()
}

func folderChainActive(id int64, folders map[int64]retrievalFolder) bool {
	seen := map[int64]bool{}
	for !seen[id] {
		f, ok := folders[id]
		if !ok {
			return false
		}
		if f.root {
			return !f.parent.Valid
		}
		if !f.parent.Valid {
			return false
		}
		seen[id] = true
		id = f.parent.Int64
	}
	return false
}

func (s *RetrievalService) readGeneration(ctx context.Context, d documentState) ([]Chunk, error) {
	if !d.chunkCount.Valid || d.chunkCount.Int64 < 0 || int64(int(d.chunkCount.Int64)) != d.chunkCount.Int64 {
		return nil, errors.New("invalid active generation chunk count")
	}
	chunks, err := s.index.ReadChunks(ctx, d.artifactKey.String, d.artifactChecksum.String, int(d.chunkCount.Int64))
	if err != nil {
		return nil, err
	}
	seen := make(map[int]bool, len(chunks))
	for _, c := range chunks {
		if c.GenerationID != d.generation.String || c.DocumentID != d.id || c.VersionNo != d.versionNo.Int64 ||
			c.ChunkNo < 0 || seen[c.ChunkNo] || strings.TrimSpace(c.Text) == "" {
			return nil, fmt.Errorf("invalid chunk identity in generation %s", d.generation.String)
		}
		seen[c.ChunkNo] = true
	}
	return chunks, nil
}

func (d documentState) candidate(chunk Chunk) candidate {
	return candidate{Payload: PointPayload{
		WorkspaceID: d.workspaceID, DocumentID: d.id, VersionNo: d.versionNo.Int64, Revision: d.revision,
		GenerationID: d.generation.String, ChunkNo: chunk.ChunkNo, DocumentCode: d.code, HeadingPath: chunk.HeadingPath,
		Body: chunk.Text, PageStart: chunk.PageStart, PageEnd: chunk.PageEnd, ContentHash: chunk.ContentHash, EmbeddingConfigID: d.configID.Int64,
	}}
}

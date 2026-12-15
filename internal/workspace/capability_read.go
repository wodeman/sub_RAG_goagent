package workspace

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/rag"
)

var (
	badCapabilityArgs         = agent.CapabilityError{Code: "INVALID_REQUEST", Message: "Invalid capability arguments"}
	capabilityDocumentMissing = agent.CapabilityError{Code: "DOCUMENT_NOT_FOUND", Message: "Document or version not found"}
)

func (s *Server) authorizeCapability(ctx context.Context, run agent.Run, code string) error {
	err := s.assertOwner(ctx, run.WorkspaceID, run.UserID)
	var business apiError
	if errors.As(err, &business) {
		return agent.CapabilityError{Code: code, Message: "Workspace access denied", Denied: true}
	}
	return err
}

func capabilityBusinessError(err error) error {
	var business apiError
	if errors.As(err, &business) {
		return agent.CapabilityError{Code: business.Code, Message: business.Info}
	}
	return err
}

func (s *Server) capabilitySearch(ctx context.Context, run agent.Run, request agent.CapabilityRequest) (any, error) {
	var args struct {
		Query string
		TopK  *int
	}
	if json.Unmarshal(request.Args, &args) != nil || strings.TrimSpace(args.Query) == "" {
		return nil, badCapabilityArgs
	}
	topK := 5
	if args.TopK != nil {
		topK = *args.TopK
	}
	if topK < 1 || topK > 20 {
		return nil, badCapabilityArgs
	}
	if s.Retrieval == nil {
		return nil, agent.CapabilityError{Code: "SEARCH_FAILED", Message: "Workspace retrieval is unavailable"}
	}
	hits, err := s.Retrieval.Search(ctx, run.UserID, run.WorkspaceID, args.Query, rag.SearchOptions{TopK: topK})
	if errors.Is(err, rag.ErrRetrievalForbidden) {
		return nil, agent.CapabilityError{Code: "SEARCH_ACCESS_DENIED", Message: "Workspace access denied", Denied: true}
	}
	if err != nil {
		return nil, agent.CapabilityError{Code: "SEARCH_FAILED", Message: "Workspace retrieval failed"}
	}
	items := make([]map[string]any, 0, len(hits))
	for _, hit := range hits {
		path := hit.HeadingPath
		if path == nil {
			path = []string{}
		}
		items = append(items, map[string]any{"documentId": hit.DocumentID, "versionId": hit.VersionID,
			"documentTitle": hit.Title, "titlePath": path, "page": hit.PageStart, "content": hit.Content})
	}
	return map[string]any{"items": items}, nil
}

type capabilityFolderItem struct {
	Type    string `json:"type"`
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Version *int64 `json:"versionId"`
}

func (s *Server) capabilityList(ctx context.Context, run agent.Run, request agent.CapabilityRequest) (any, error) {
	var args struct {
		FolderID *int64
		Limit    *int
	}
	if json.Unmarshal(request.Args, &args) != nil {
		return nil, badCapabilityArgs
	}
	limit := 100
	if args.Limit != nil {
		limit = *args.Limit
	}
	if limit < 1 || limit > 200 || (args.FolderID != nil && *args.FolderID <= 0) {
		return nil, badCapabilityArgs
	}
	if err := s.authorizeCapability(ctx, run, "FOLDER_ACCESS_DENIED"); err != nil {
		return nil, err
	}
	var folderID int64
	if args.FolderID == nil {
		err := s.treeTransaction(ctx, run.WorkspaceID, func(ctx context.Context, tx *sql.Tx) error {
			root, err := ensureRoot(ctx, tx, run.WorkspaceID)
			folderID = root.ID
			return err
		})
		if err != nil {
			return nil, capabilityBusinessError(err)
		}
	} else {
		folderID = *args.FolderID
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := accessibleFolder(ctx, tx, run.WorkspaceID, folderID, 0); err != nil {
		return nil, capabilityBusinessError(err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT item_type,id,item_name,version_id FROM (
  SELECT 0 AS item_type,f.id,f.name AS item_name,NULL AS version_id FROM folder f
   WHERE f.workspace_id=? AND f.parent_id=? AND f.status=0
  UNION ALL
  SELECT 1,d.id,d.file_name,v.id FROM document d JOIN document_version v
    ON v.document_id=d.id AND v.version_no=d.current_version_no
   WHERE d.workspace_id=? AND d.parent_id=? AND d.owner_user_id=? AND d.status=2
  ) items ORDER BY item_type,BINARY item_name,id LIMIT ?`, run.WorkspaceID, folderID, run.WorkspaceID, folderID, run.UserID, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]capabilityFolderItem, 0, limit+1)
	for rows.Next() {
		var item capabilityFolderItem
		var kind int
		if err := rows.Scan(&kind, &item.ID, &item.Name, &item.Version); err != nil {
			return nil, err
		}
		item.Type = "folder"
		if kind == 1 {
			item.Type = "document"
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	truncated := len(items) > limit
	if truncated {
		items = items[:limit]
	}
	return map[string]any{"folderId": args.FolderID, "items": items, "truncated": truncated}, nil
}

var versionLineBreak = regexp.MustCompile(`\r\n|[\n\v\f\r\x{85}\x{2028}\x{2029}]`)

type versionPage struct {
	DocumentID int64  `json:"documentId"`
	VersionID  int64  `json:"versionId"`
	Title      string `json:"documentTitle"`
	Start      int    `json:"startLine"`
	End        int    `json:"endLine"`
	More       bool   `json:"hasMore"`
	Content    string `json:"content"`
}

func paginateVersion(page versionPage, text string, limit int) versionPage {
	lines := versionLineBreak.Split(text, -1)
	from := min(page.Start-1, len(lines))
	to := min(from+limit, len(lines))
	page.End = to
	if to == from {
		page.End = page.Start - 1
	}
	page.Content = strings.Join(lines[from:to], "\n")
	page.More = to < len(lines)
	return page
}

func (s *Server) capabilityGet(ctx context.Context, run agent.Run, request agent.CapabilityRequest) (any, error) {
	var args struct {
		DocumentID, VersionID int64
		StartLine, LineCount  *int
	}
	if json.Unmarshal(request.Args, &args) != nil || args.DocumentID <= 0 || args.VersionID <= 0 {
		return nil, badCapabilityArgs
	}
	start, limit := 1, 200
	if args.StartLine != nil {
		start = *args.StartLine
	}
	if args.LineCount != nil {
		limit = *args.LineCount
	}
	if start < 1 || limit < 1 || limit > 500 {
		return nil, badCapabilityArgs
	}
	if err := s.authorizeCapability(ctx, run, "DOCUMENT_ACCESS_DENIED"); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var parent int64
	var title, name, bucket, path, contentType, digest string
	err = tx.QueryRowContext(ctx, `SELECT d.parent_id,d.title,d.file_name,v.bucket_name,v.storage_path,v.content_type,v.content_hash
  FROM document d JOIN document_version v ON v.document_id=d.id
  WHERE d.id=? AND v.id=? AND d.workspace_id=? AND d.owner_user_id=? AND d.status=2`,
		args.DocumentID, args.VersionID, run.WorkspaceID, run.UserID).Scan(&parent, &title, &name, &bucket, &path, &contentType, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, capabilityDocumentMissing
	}
	if err != nil {
		return nil, err
	}
	if _, err := accessibleFolder(ctx, tx, run.WorkspaceID, parent, 0); err != nil {
		return nil, capabilityBusinessError(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	body, err := s.objects.Open(ctx, bucket, path)
	if err != nil {
		return nil, capabilityBusinessError(documentReadError(err))
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, s.cfg.MaxUploadBytes+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	invalidSource := agent.CapabilityError{Code: "DOCUMENT_PARSE_FAILED", Message: "The requested version could not be parsed"}
	if int64(len(raw)) > s.cfg.MaxUploadBytes || !strings.EqualFold(digest, hex.EncodeToString(sum[:])) {
		return nil, invalidSource
	}
	blocks, err := rag.Parse(ctx, name, contentType, raw)
	if err != nil {
		return nil, invalidSource
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		parts = append(parts, block.Text)
	}
	return paginateVersion(versionPage{DocumentID: args.DocumentID, VersionID: args.VersionID, Title: title, Start: start}, strings.Join(parts, "\n"), limit), nil
}

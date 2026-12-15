package workspace

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/wodeman/sub_RAG_goagent/internal/agent"
	"github.com/wodeman/sub_RAG_goagent/internal/harness"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/provider"
	"github.com/wodeman/sub_RAG_goagent/internal/harness/store"
)

func (s *Server) ConfigureAgent() {
	s.agent = &agent.Service{
		Store:   agent.Store{DB: s.db},
		Runtime: agent.NewRuntime(s.cfg.HexgentRuntimeURL, s.cfg.HexgentIntegrationToken, 0),
	}
}

func (s *Server) ConfigureHarness() *harness.Runtime {
	s.ConfigureAgent()
	s.agent.Store.NewConversationMode = s.cfg.Agent.RuntimeMode
	runtime := harness.New(s.agent, store.MySQL{DB: s.db}, provider.New(
		s.cfg.Provider.Protocol, s.cfg.Agent.ChatEndpoint, s.cfg.Agent.ChatAPIKey, s.cfg.Agent.ChatModel,
	), s.agentTools())
	runtime.Context.Window, runtime.Context.OutputReserve = s.cfg.Agent.ContextWindow, s.cfg.Agent.OutputReserve
	runtime.Pipeline.MaxWorkers = s.cfg.Agent.MaxWorkers
	runtime.Pipeline.Objects = harnessResults{objects: s.objects, bucket: s.cfg.MinIOBucket}
	runtime.Pipeline.MutationReceipt = s.harnessMutationReceipt
	s.agent.InProcess = runtime
	return runtime
}

func (s *Server) agentTools() map[string]agent.Tool {
	return map[string]agent.Tool{
		"search_workspace": s.capabilitySearch, "list_folder": s.capabilityList,
		"get_document": s.capabilityGet, "create_document": s.capabilityMutation, "update_document": s.capabilityMutation,
	}
}

func (s *Server) registerAgentRoutes(mux *http.ServeMux) {
	service := s.agent
	s.route(mux, "POST /api/v1/workspaces/{workspaceId}/conversations", true, func(w http.ResponseWriter, r *http.Request, user, workspace int64) (any, error) {
		input, err := readData[struct{ Title string }](w, r, 4096)
		if err != nil {
			return nil, err
		}
		if utf8.RuneCountInString(input.Title) > 255 {
			return nil, invalid
		}
		return service.Store.CreateConversation(r.Context(), workspace, user, input.Title)
	})
	s.route(mux, "GET /api/v1/conversations", true, func(_ http.ResponseWriter, r *http.Request, user, _ int64) (any, error) {
		return service.Store.Conversations(r.Context(), user)
	})
	s.route(mux, "GET /api/v1/conversations/{conversationId}", true, func(_ http.ResponseWriter, r *http.Request, user, _ int64) (any, error) {
		detail, err := service.Store.Conversation(r.Context(), r.PathValue("conversationId"), user)
		if err != nil {
			return nil, agentAPIError(err)
		}
		if err := service.LoadMessages(r.Context(), &detail); err != nil {
			return nil, agentAPIError(agent.ErrUnavailable)
		}
		return detail, nil
	})
	s.route(mux, "POST /api/v1/conversations/{conversationId}/runs", true, func(w http.ResponseWriter, r *http.Request, user, _ int64) (any, error) {
		input, err := readData[agent.StartInput](w, r, 1<<20)
		if err != nil {
			return nil, err
		}
		run, err := service.Start(r.Context(), r.PathValue("conversationId"), user, input)
		return run, agentAPIError(err)
	})
	s.route(mux, "POST /api/v1/conversations/{conversationId}/runs/{runId}/{command}", true, func(w http.ResponseWriter, r *http.Request, user, _ int64) (any, error) {
		var input struct{ Data *struct{ Instruction string } }
		err := readAgentJSON(w, r, 1<<20, &input)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, invalid
		}
		instruction := ""
		if input.Data != nil {
			instruction = input.Data.Instruction
		}
		run, err := service.Control(r.Context(), r.PathValue("conversationId"), r.PathValue("runId"), user, r.PathValue("command"), instruction)
		return run, agentAPIError(err)
	})
	s.agentUserRoute(mux, "GET /api/agent-runs/{runId}/events", 0, service.Stream)
	s.agentUserRoute(mux, "POST /api/agent-runs/{runId}/reconcile", http.StatusAccepted, func(_ http.ResponseWriter, r *http.Request, user int64) error {
		return service.Reconcile(r.Context(), r.PathValue("runId"), r.URL.Query().Get("commandId"), user)
	})
	s.agentUserRoute(mux, "POST /api/agent-runs/{runId}/permissions/{requestId}", http.StatusAccepted, func(w http.ResponseWriter, r *http.Request, user int64) error {
		var input agent.PermissionDecision
		if readAgentJSON(w, r, 4096, &input) != nil {
			return agent.ErrInvalid
		}
		return service.ResolvePermission(r.Context(), r.PathValue("runId"), r.PathValue("requestId"), user, input)
	})
	agentInternalRoute(mux, "POST /internal/v1/agent-runs/lifecycle", s.cfg.HexgentLifecycleToken, func(w http.ResponseWriter, r *http.Request) {
		var input agent.LifecycleEvent
		if readAgentJSON(w, r, 1<<20, &input) != nil {
			writeAgentStatus(w, agent.ErrInvalid)
			return
		}
		writeAgentStatus(w, service.Project(r.Context(), input))
	})
	agentInternalRoute(mux, "POST /internal/v1/agent-runs/permissions", s.cfg.HexgentLifecycleToken, func(w http.ResponseWriter, r *http.Request) {
		var input agent.PermissionRequest
		if readAgentJSON(w, r, 16<<10, &input) != nil {
			writeAgentStatus(w, agent.ErrInvalid)
			return
		}
		writeAgentStatus(w, service.ReceivePermission(r.Context(), input))
	})
	tools := s.agentTools()
	agentInternalRoute(mux, "POST /internal/agent/capabilities/invoke", s.cfg.HexgentCapabilityToken, func(w http.ResponseWriter, r *http.Request) {
		var input agent.CapabilityRequest
		limit := 6*s.cfg.MaxUploadBytes + (1 << 20)
		if readAgentJSON(w, r, limit, &input) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		result := service.Store.Invoke(r.Context(), input, tools)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if err := json.NewEncoder(w).Encode(result); err != nil {
			slog.Debug("write capability response", "error", err)
		}
	})
}

func readAgentJSON(w http.ResponseWriter, r *http.Request, limit int64, dest any) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dest); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return agent.ErrInvalid
	}
	return nil
}

func agentInternalRoute(mux *http.ServeMux, pattern, token string, action http.HandlerFunc) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(token) == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		action(w, r)
	})
}

func (s *Server) agentUserRoute(mux *http.ServeMux, pattern string, success int, action func(http.ResponseWriter, *http.Request, int64) error) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		claims, err := s.authenticate(r)
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := action(w, r, claims.userID()); err != nil {
			writeAgentStatus(w, err)
			return
		}
		if success != 0 {
			w.WriteHeader(success)
		}
	})
}

func agentAPIError(err error) error {
	switch {
	case errors.Is(err, agent.ErrNotFound):
		return apiError{"A404", "Agent resource not found"}
	case errors.Is(err, agent.ErrForbidden):
		return apiError{"U403", "Agent resource access denied"}
	case errors.Is(err, agent.ErrConflict):
		return apiError{"A409", "Agent operation conflicts with current state"}
	case errors.Is(err, agent.ErrUnavailable):
		return apiError{"A503", "Hexgent Runtime result is unknown"}
	case errors.Is(err, agent.ErrRejected):
		return apiError{"A422", "Hexgent Runtime rejected the request"}
	case errors.Is(err, agent.ErrInvalid):
		return invalid
	default:
		return err
	}
}

func writeAgentStatus(w http.ResponseWriter, err error) {
	status := http.StatusOK
	switch {
	case err == nil:
	case errors.Is(err, agent.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, agent.ErrForbidden):
		status = http.StatusForbidden
	case errors.Is(err, agent.ErrConflict):
		status = http.StatusConflict
	case errors.Is(err, agent.ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, agent.ErrUnavailable):
		status = http.StatusBadGateway
	case errors.Is(err, agent.ErrRejected):
		status = http.StatusUnprocessableEntity
	default:
		slog.Error("agent HTTP request failed", "error", err)
		status = http.StatusInternalServerError
	}
	w.WriteHeader(status)
}

type harnessResults struct {
	objects ObjectStore
	bucket  string
}

func (s harnessResults) PutResult(ctx context.Context, key string, data []byte) error {
	return s.objects.Put(ctx, s.bucket, key, "application/json", bytes.NewReader(data), int64(len(data)))
}

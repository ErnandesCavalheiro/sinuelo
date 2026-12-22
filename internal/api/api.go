// Package api exposes the HTTP/JSON v1 API (docs/decisions.md D12).
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/agent"
	"github.com/ErnandesCavalheiro/sinuelo/internal/deltas"
	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/llm"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

const maxBody = 1 << 20

type Server struct {
	Store  *store.Store
	Logger *slog.Logger
	// TaskLease is how long a tool worker holds a task between heartbeats (default 30s).
	TaskLease time.Duration
	// Stopping, once closed, makes requests that wait for a run answer now, so
	// they do not hold up a shutdown. Nil means never.
	Stopping <-chan struct{}

	routes []*http.ServeMux
	tasks  taskWake
	runs   runWake
	deltas deltas.Hub
}

// Route names the pattern a request matches, like "GET /v1/runs/{id}":
// a label for metrics that does not grow with the number of runs.
func (s *Server) Route(r *http.Request) string {
	for i := len(s.routes) - 1; i >= 0; i-- {
		if _, p := s.routes[i].Handler(r); p != "" && p != "/v1/" {
			return p
		}
	}
	return "unmatched"
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)

	v1 := http.NewServeMux()
	v1.HandleFunc("POST /v1/agents", s.createAgent)
	v1.HandleFunc("GET /v1/agents", s.listAgents)
	v1.HandleFunc("GET /v1/agents/{id}", s.getAgent)
	v1.HandleFunc("POST /v1/runs", s.createRun)
	v1.HandleFunc("GET /v1/runs", s.listRuns)
	v1.HandleFunc("GET /v1/runs/{id}", s.getRun)
	v1.HandleFunc("GET /v1/runs/{id}/events", s.listEvents)
	v1.HandleFunc("GET /v1/runs/{id}/steps", s.listSteps)
	v1.HandleFunc("POST /v1/runs/{id}/cancel", s.cancelRun)
	v1.HandleFunc("GET /v1/workers", s.listWorkers)
	v1.HandleFunc("POST /v1/runs/{id}/resume", s.resumeRun)
	v1.HandleFunc("POST /v1/runs/{id}/approvals/{aid}", s.decideApproval)
	v1.HandleFunc("POST /v1/runs/{id}/messages", s.sendMessage)
	v1.HandleFunc("POST /v1/runs/{id}/end", s.endConversation)
	v1.HandleFunc("POST /v1/runs/{id}/steps/{key}/reconcile", s.reconcileStep)
	v1.HandleFunc("GET /v1/approvals", s.listApprovals)
	v1.HandleFunc("POST /v1/tasks/poll", s.pollTask)
	v1.HandleFunc("POST /v1/tasks/{id}/heartbeat", s.heartbeatTask)
	v1.HandleFunc("POST /v1/tasks/{id}/complete", s.completeTask)
	v1.HandleFunc("POST /v1/tasks/{id}/fail", s.failTask)
	mux.Handle("/v1/", s.auth(v1))
	s.routes = []*http.ServeMux{mux, v1}

	return s.logRequests(mux)
}

// ---- middleware ----

type tenantKey struct{}

func tenant(r *http.Request) uuid.UUID { return r.Context().Value(tenantKey{}).(uuid.UUID) }

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || key == "" {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing bearer API key")
			return
		}
		tid, err := s.Store.Authenticate(r.Context(), key)
		if err != nil {
			if errors.Is(err, store.ErrUnauthorized) {
				writeError(w, http.StatusUnauthorized, "unauthorized", "invalid API key")
				return
			}
			s.internal(w, r, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tenantKey{}, tid)))
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }

// Flush keeps SSE working through the logging wrapper.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)
		s.Logger.Debug("http", "method", r.Method, "path", r.URL.Path, "status", rec.status,
			"duration_ms", time.Since(start).Milliseconds())
	})
}

// ---- helpers ----

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]apiError{"error": {Code: code, Message: msg}})
}

func (s *Server) internal(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return // client went away (long poll, SSE); nothing to answer
	}
	if store.Unavailable(err) {
		s.Logger.Warn("database unavailable", "path", r.URL.Path, "err", err)
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "unavailable", "database temporarily unavailable; retry")
		return
	}
	s.Logger.Error("internal error", "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "internal", "internal error")
}

func (s *Server) storeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, llm.ErrUnpricedModel):
		writeError(w, http.StatusUnprocessableEntity, "unpriced_model", err.Error())
	case errors.Is(err, store.ErrConflict), errors.Is(err, events.ErrInvalidEvent):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	default:
		s.internal(w, r, err)
	}
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "reading body: "+err.Error())
		return false
	}
	// Some of it is stored outside the journal, which cleans its own.
	dec := json.NewDecoder(bytes.NewReader(events.Storable(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func pathID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "invalid id")
		return uuid.Nil, false
	}
	return id, true
}

func limitParam(r *http.Request, def, max int) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n <= 0 {
		return def
	}
	return min(n, max)
}

func isJSONObject(raw json.RawMessage) bool {
	var m map[string]any
	return json.Unmarshal(raw, &m) == nil && m != nil
}

// ---- handlers ----

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.Pool.Ping(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "database unreachable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) createAgent(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name          string          `json:"name"`
		Configuration json.RawMessage `json:"configuration"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "name is required")
		return
	}
	if !isJSONObject(req.Configuration) {
		writeError(w, http.StatusBadRequest, "invalid_request", "configuration must be a JSON object")
		return
	}
	if err := agent.ValidateConfig(req.Configuration); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_configuration", err.Error())
		return
	}
	a, created, err := s.Store.CreateAgent(r.Context(), tenant(r), req.Name, req.Configuration)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, a)
}

func (s *Server) listAgents(w http.ResponseWriter, r *http.Request) {
	agents, err := s.Store.ListAgents(r.Context(), tenant(r), limitParam(r, 50, 200))
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": agents})
}

func (s *Server) getAgent(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	a, err := s.Store.GetAgent(r.Context(), tenant(r), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (s *Server) createRun(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AgentID   uuid.UUID       `json:"agent_id"`
		AgentName string          `json:"agent_name"`
		Input     json.RawMessage `json:"input"`
		Limits    events.Limits   `json:"limits"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if (req.AgentID == uuid.Nil) == (req.AgentName == "") {
		writeError(w, http.StatusBadRequest, "invalid_request", "exactly one of agent_id or agent_name is required")
		return
	}
	if !isJSONObject(req.Input) {
		writeError(w, http.StatusBadRequest, "invalid_request", "input must be a JSON object")
		return
	}
	l := req.Limits
	if (l.MaxSteps != nil && *l.MaxSteps <= 0) || (l.MaxCost != nil && *l.MaxCost <= 0) ||
		(l.MaxDurationSeconds != nil && *l.MaxDurationSeconds <= 0) {
		writeError(w, http.StatusBadRequest, "invalid_request", "limits must be positive")
		return
	}
	run, created, err := s.Store.CreateRun(r.Context(), tenant(r), store.CreateRunParams{
		AgentID: req.AgentID, AgentName: req.AgentName, Input: req.Input, Limits: l,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "agent_not_found", err.Error())
			return
		}
		s.storeError(w, r, err)
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, run)
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p := store.ListRunsParams{Status: domain.RunStatus(strings.ToUpper(q.Get("status"))), Limit: limitParam(r, 50, 200),
		IDMatch: strings.ReplaceAll(q.Get("id"), "-", "")}
	if p.IDMatch != "" && !isHex(p.IDMatch) {
		writeError(w, http.StatusBadRequest, "invalid_request", "id must be hex digits (a full or short run id)")
		return
	}
	if p.Status != "" && !p.Status.Valid() {
		writeError(w, http.StatusBadRequest, "invalid_request", "unknown status")
		return
	}
	for name, dst := range map[string]*uuid.UUID{"agent_id": &p.AgentID, "cursor": &p.Before} {
		if v := q.Get(name); v != "" {
			id, err := uuid.Parse(v)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request", "invalid "+name)
				return
			}
			*dst = id
		}
	}
	runs, err := s.Store.ListRuns(r.Context(), tenant(r), p)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	resp := map[string]any{"data": runs}
	if len(runs) == p.Limit {
		resp["next_cursor"] = runs[len(runs)-1].ID
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		// ?from=turn starts at the latest turn, to follow the reply to it.
		if r.URL.Query().Get("from") == "turn" {
			start, err := s.turnStart(r.Context(), tenant(r), id)
			if err != nil {
				s.storeError(w, r, err)
				return
			}
			after = start
		}
		if last, err := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64); err == nil {
			after = last
		}
		s.streamEvents(w, r, id, after)
		return
	}
	evs, err := s.Store.ListEvents(r.Context(), tenant(r), id, max(after, 0), limitParam(r, 500, 1000))
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if evs == nil {
		evs = []events.Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": evs})
}

func (s *Server) listSteps(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	steps, err := s.Store.ListSteps(r.Context(), tenant(r), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if steps == nil {
		steps = []store.Step{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": steps})
}

func (s *Server) cancelRun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength > 0 && !decodeBody(w, r, &req) {
		return
	}
	if req.Reason == "" {
		req.Reason = "user_requested"
	}
	run, err := s.Store.RequestCancel(r.Context(), tenant(r), id, req.Reason)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, run)
}

func (s *Server) listWorkers(w http.ResponseWriter, r *http.Request) {
	workers, err := s.Store.ListWorkers(r.Context())
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if workers == nil {
		workers = []store.WorkerInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": workers})
}

func isHex(s string) bool {
	for _, c := range strings.ToLower(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return len(s) > 0 && len(s) <= 32
}

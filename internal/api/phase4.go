package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// streamEvents serves the run journal as Server-Sent Events. Each event's id
// is its sequence, so clients resume with Last-Event-ID. The stream ends once
// the run is terminal and fully delivered.
func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request, runID uuid.UUID, after int64) {
	ctx := r.Context()
	tid := tenant(r)
	if _, err := s.Store.GetRun(ctx, tid, runID); err != nil {
		s.storeError(w, r, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "internal", "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	keepalive := time.Now()
	for {
		evs, err := s.Store.ListEvents(ctx, tid, runID, after, 500)
		if err != nil {
			return
		}
		for _, e := range evs {
			data, _ := json.Marshal(e)
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Sequence, e.Type, data)
			after = e.Sequence
		}
		if len(evs) > 0 {
			flusher.Flush()
			keepalive = time.Now()
		}
		if len(evs) < 500 {
			run, err := s.Store.GetRun(ctx, tid, runID)
			if err != nil || (run.Status.Terminal() && run.LastSequence <= after) {
				return
			}
		}
		if time.Since(keepalive) > 15*time.Second {
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
			keepalive = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Server) resumeRun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		Limits *events.Limits `json:"limits"`
	}
	if r.ContentLength > 0 && !decodeBody(w, r, &req) {
		return
	}
	if _, err := s.Store.Resume(r.Context(), tenant(r), id, req.Limits); err != nil {
		s.storeError(w, r, err)
		return
	}
	s.getRun(w, r)
}

func (s *Server) decideApproval(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	aid, err := uuid.Parse(r.PathValue("aid"))
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "invalid approval id")
		return
	}
	var req struct {
		Decision  string `json:"decision"` // approve | reject
		Comment   string `json:"comment"`
		DecidedBy string `json:"decided_by"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	var approve bool
	switch strings.ToLower(req.Decision) {
	case "approve", "approved":
		approve = true
	case "reject", "rejected":
	default:
		writeError(w, http.StatusBadRequest, "invalid_request", `decision must be "approve" or "reject"`)
		return
	}
	if err := s.Store.DecideApproval(r.Context(), tenant(r), id, aid, approve, req.Comment, req.DecidedBy); err != nil {
		s.storeError(w, r, err)
		return
	}
	s.getRun(w, r)
}

func (s *Server) listApprovals(w http.ResponseWriter, r *http.Request) {
	var runID uuid.UUID
	if v := r.URL.Query().Get("run_id"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid run_id")
			return
		}
		runID = id
	}
	list, err := s.Store.ListApprovals(r.Context(), tenant(r), r.URL.Query().Get("status"), runID, limitParam(r, 50, 200))
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if list == nil {
		list = []store.Approval{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": list})
}

func (s *Server) reconcileStep(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		Outcome string          `json:"outcome"` // completed | failed | retry
		Output  json.RawMessage `json:"output"`
		Message string          `json:"message"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	_, err := s.Store.Reconcile(r.Context(), tenant(r), id, r.PathValue("key"), store.ReconcileOutcome(req.Outcome), req.Output, req.Message)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	s.getRun(w, r)
}

// ---- tool worker protocol ----

func (s *Server) taskLease() time.Duration {
	if s.TaskLease > 0 {
		return s.TaskLease
	}
	return 30 * time.Second
}

// maxTasksPerPoll caps max_tasks: a worker with more free slots polls again.
const maxTasksPerPoll = 100

func (s *Server) pollTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WorkerID    string              `json:"worker_id"`
		Queues      []string            `json:"queues"`
		Serves      map[string][]string `json:"serves"` // agent name -> its tools this worker runs
		Tools       []string            `json:"tools"`
		WaitSeconds int                 `json:"wait_seconds"`
		// MaxTasks > 0 asks for up to that many tasks in one response,
		// {"tasks": [...]}: a worker passes its free slots. Without it the
		// response is a single task, as before.
		MaxTasks int `json:"max_tasks"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if len(req.Tools) > 0 && len(req.Serves) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request",
			`"tools" was replaced by "serves": {"<agent>": ["<tool>", ...]}; tasks are routed by agent and tool`)
		return
	}
	var serves []store.AgentTool
	for agent, tools := range req.Serves {
		for _, t := range tools {
			serves = append(serves, store.AgentTool{Agent: agent, Tool: t})
		}
	}
	if req.WorkerID == "" || len(serves) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", `worker_id and serves ({"<agent>": ["<tool>"]}) are required`)
		return
	}
	if len(req.Queues) == 0 {
		req.Queues = []string{"default"}
	}
	wait := time.Duration(min(max(req.WaitSeconds, 0), 30)) * time.Second
	deadline := time.Now().Add(wait)
	s.tasks.start(s.Store, &s.runs, s.Logger.Warn)
	want := min(max(req.MaxTasks, 1), maxTasksPerPoll)
	for {
		waiter := s.tasks.register(tenant(r), serves) // before looking, so a task added meanwhile wakes us
		tasks, err := s.Store.ClaimTasks(r.Context(), tenant(r), req.WorkerID, req.Queues, serves, s.taskLease(), want)
		if err != nil || len(tasks) > 0 || time.Now().After(deadline) {
			s.tasks.unregister(waiter)
		}
		if len(tasks) == want {
			s.tasks.wake(tenant(r), nil) // more may be queued: let the next poll look
		}
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			s.storeError(w, r, err)
			return
		}
		if len(tasks) > 0 {
			if req.MaxTasks > 0 {
				writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
			} else {
				writeJSON(w, http.StatusOK, tasks[0])
			}
			return
		}
		if time.Now().After(deadline) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		select {
		case <-r.Context().Done():
			s.tasks.unregister(waiter)
			return
		case <-waiter.ch: // woken, and already out of the list
		case <-time.After(min(s.tasks.fallback(), time.Until(deadline))):
			s.tasks.unregister(waiter)
		}
	}
}

func taskID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) { return pathID(w, r) }

type tokenReq struct {
	FencingToken int64 `json:"fencing_token"`
}

func (s *Server) taskError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrLeaseLost) {
		writeError(w, http.StatusConflict, "lease_lost", "task lease lost: another worker owns it or it finished")
		return
	}
	s.storeError(w, r, err)
}

func (s *Server) heartbeatTask(w http.ResponseWriter, r *http.Request) {
	id, ok := taskID(w, r)
	if !ok {
		return
	}
	var req tokenReq
	if !decodeBody(w, r, &req) {
		return
	}
	exp, err := s.Store.HeartbeatTask(r.Context(), tenant(r), id, req.FencingToken, s.taskLease())
	if err != nil {
		s.taskError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"lease_expires_at": exp})
}

func (s *Server) completeTask(w http.ResponseWriter, r *http.Request) {
	id, ok := taskID(w, r)
	if !ok {
		return
	}
	var req struct {
		FencingToken int64           `json:"fencing_token"`
		Output       json.RawMessage `json:"output"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if len(req.Output) == 0 {
		req.Output = json.RawMessage(`null`)
	}
	if err := s.Store.CompleteTask(r.Context(), tenant(r), id, req.FencingToken, req.Output); err != nil {
		s.taskError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) failTask(w http.ResponseWriter, r *http.Request) {
	id, ok := taskID(w, r)
	if !ok {
		return
	}
	var req struct {
		FencingToken      int64             `json:"fencing_token"`
		Kind              store.TaskFailure `json:"kind"`
		Error             events.ErrorInfo  `json:"error"`
		RetryAfterSeconds float64           `json:"retry_after_seconds"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	switch req.Kind {
	case store.TaskPermanent, store.TaskNotProcessed, store.TaskAmbiguous:
	default:
		writeError(w, http.StatusBadRequest, "invalid_request", "kind must be permanent, not_processed or ambiguous")
		return
	}
	if req.Error.Code == "" {
		req.Error.Code = "tool_error"
	}
	err := s.Store.FailTask(r.Context(), tenant(r), id, req.FencingToken, req.Kind, req.Error,
		time.Duration(req.RetryAfterSeconds*float64(time.Second)))
	if err != nil {
		s.taskError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// sendMessage: the next user message of a conversation.
func (s *Server) sendMessage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		Message string `json:"message"`
		From    string `json:"from"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Message) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "message is required")
		return
	}
	if err := s.Store.SendMessage(r.Context(), tenant(r), id, req.Message, req.From); err != nil {
		s.storeError(w, r, err)
		return
	}
	s.getRun(w, r)
}

// endConversation: complete the run after the agent's current reply.
func (s *Server) endConversation(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.Store.EndConversation(r.Context(), tenant(r), id); err != nil {
		s.storeError(w, r, err)
		return
	}
	s.getRun(w, r)
}

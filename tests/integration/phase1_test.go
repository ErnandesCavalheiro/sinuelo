// Integration tests against a real PostgreSQL.
// Run with: SINUELO_TEST_DATABASE_URL=postgres://... go test ./tests/integration/...
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/api"
	"github.com/ErnandesCavalheiro/sinuelo/internal/chaos"
	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

var st *store.Store

func TestMain(m *testing.M) {
	// A database of their own: a `sinuelo dev` running against the main
	// database must not pick up the tests' runs (its workers serve every tenant).
	url := os.Getenv("SINUELO_TEST_DATABASE_URL")
	explicit := url != ""
	if !explicit {
		url = "postgres://sinuelo:sinuelo@localhost:55432/sinuelo_test?sslmode=disable"
	}
	if err := store.EnsureDatabase(context.Background(), url); err != nil {
		// A database someone asked for must work: skipping would report
		// success without having run a single test.
		if explicit {
			println("integration tests failed: SINUELO_TEST_DATABASE_URL is set but unusable (" + err.Error() + ")")
			os.Exit(1)
		}
		println("integration tests skipped: can't reach Postgres (" + err.Error() + ")")
		println("start it with: docker compose up -d")
		os.Exit(0)
	}
	if err := store.Migrate(url); err != nil {
		panic(err)
	}
	var err error
	st, err = store.Open(context.Background(), url)
	if err != nil {
		panic(err)
	}
	databaseURL = url
	st.Observer = checks.observe(st)
	code := m.Run()
	st.Close()
	for _, f := range checks.failed {
		println(f)
		code = 1
	}
	os.Exit(code)
}

var databaseURL string

type env struct {
	noWorker bool // events appended without a lease
	t        *testing.T
	srv      *httptest.Server
	key      string
	tenant   uuid.UUID
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	tn, err := st.CreateTenant(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	key, err := st.CreateAPIKey(ctx, tn.ID)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer((&api.Server{Store: st, Logger: logger, TaskLease: 400 * time.Millisecond}).Handler())
	t.Cleanup(srv.Close)
	// Runs after the test's workers stop: whatever the test did, the
	// journal and projections must still agree.
	e := &env{t: t, srv: srv, key: key, tenant: tn.ID}
	t.Cleanup(func() {
		vs, err := chaos.Check(context.Background(), st, tn.ID, chaos.Options{SkipLeases: e.noWorker})
		if err != nil {
			t.Errorf("invariant check: %v", err)
		}
		for _, v := range vs {
			t.Errorf("invariant violated: %s", v)
		}
	})
	return e
}

func (e *env) do(method, path string, body any, headers map[string]string, out any) int {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rdr)
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			e.t.Fatalf("decode %s %s: %v", method, path, err)
		}
	}
	return resp.StatusCode
}

func (e *env) createAgent(name string) store.Agent {
	e.t.Helper()
	var a store.Agent
	code := e.do("POST", "/v1/agents", map[string]any{
		"name": name, "configuration": map[string]any{"model": "fake:echo", "instructions": "be brief"},
	}, nil, &a)
	if code != http.StatusCreated && code != http.StatusOK {
		e.t.Fatalf("create agent: %d", code)
	}
	return a
}

func (e *env) createRun(agentID uuid.UUID, idemKey string) (store.Run, int) {
	e.t.Helper()
	var r store.Run
	h := map[string]string{}
	if idemKey != "" {
		h["Idempotency-Key"] = idemKey
	}
	code := e.do("POST", "/v1/runs", map[string]any{
		"agent_id": agentID, "input": map[string]any{"message": "Analyze customer 123"},
		"limits": map[string]any{"max_steps": 10, "max_cost": 0.5},
	}, h, &r)
	return r, code
}

func TestAuthRequired(t *testing.T) {
	e := newEnv(t)
	e.key = "sk_wrong"
	if code := e.do("GET", "/v1/runs", nil, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("got %d", code)
	}
	resp, err := http.Get(e.srv.URL + "/health")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("health: %v %v", err, resp)
	}
}

func TestAgentVersioning(t *testing.T) {
	e := newEnv(t)
	a1 := e.createAgent("support")
	same := e.createAgent("support") // identical config: no new version
	var a2 store.Agent
	e.do("POST", "/v1/agents", map[string]any{"name": "support",
		"configuration": map[string]any{"model": "fake:echo", "instructions": "changed"}}, nil, &a2)
	if a1.Version != 1 || same.ID != a1.ID || a2.Version != 2 {
		t.Fatalf("versions %d %d(%v) %d", a1.Version, same.Version, same.ID == a1.ID, a2.Version)
	}
	if code := e.do("POST", "/v1/agents", map[string]any{"name": "x", "configuration": map[string]any{}}, nil, nil); code != 400 {
		t.Fatalf("agent without model accepted: %d", code)
	}
}

func TestCreateAndGetRun(t *testing.T) {
	e := newEnv(t)
	a := e.createAgent("analyst")
	run, code := e.createRun(a.ID, "")
	if code != http.StatusCreated || run.Status != domain.RunPending || run.AgentVersion != 1 {
		t.Fatalf("create run: %d %+v", code, run)
	}
	if run.Limits.MaxSteps == nil || *run.Limits.MaxSteps != 10 {
		t.Fatalf("limits not stored: %+v", run.Limits)
	}

	var got store.Run
	if code := e.do("GET", "/v1/runs/"+run.ID.String(), nil, nil, &got); code != 200 || got.ID != run.ID {
		t.Fatalf("get run: %d", code)
	}

	var evs struct{ Data []events.Event }
	e.do("GET", "/v1/runs/"+run.ID.String()+"/events", nil, nil, &evs)
	if len(evs.Data) != 1 || evs.Data[0].Type != events.RunCreated || evs.Data[0].Sequence != 1 {
		t.Fatalf("events: %+v", evs.Data)
	}

	if _, code := e.createRun(uuid.New(), ""); code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown agent: %d", code)
	}
}

func TestTenantIsolation(t *testing.T) {
	a := newEnv(t)
	b := newEnv(t)
	run, _ := a.createRun(a.createAgent("x").ID, "")
	if code := b.do("GET", "/v1/runs/"+run.ID.String(), nil, nil, nil); code != 404 {
		t.Fatalf("tenant b saw tenant a's run: %d", code)
	}
	if _, code := b.createRun(a.createAgent("y").ID, ""); code != http.StatusUnprocessableEntity {
		t.Fatalf("tenant b used tenant a's agent: %d", code)
	}
}

func TestIdempotentCreateUnderConcurrency(t *testing.T) {
	e := newEnv(t)
	a := e.createAgent("idem")
	var wg sync.WaitGroup
	ids := make(chan uuid.UUID, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, code := e.createRun(a.ID, "same-key")
			if code != 200 && code != 201 {
				t.Errorf("code %d", code)
			}
			ids <- r.ID
		}()
	}
	wg.Wait()
	close(ids)
	seen := map[uuid.UUID]bool{}
	for id := range ids {
		seen[id] = true
	}
	if len(seen) != 1 {
		t.Fatalf("idempotency key produced %d runs", len(seen))
	}
}

func TestIdempotencyKeyIsScopedToTenantAndReplaysOriginalRun(t *testing.T) {
	a := newEnv(t)
	b := newEnv(t)
	first, code := a.createRun(a.createAgent("idem-a").ID, "shared-key")
	if code != http.StatusCreated {
		t.Fatalf("first create: %d", code)
	}
	replayed, code := a.createRun(a.createAgent("unused-a").ID, "shared-key")
	if code != http.StatusOK || replayed.ID != first.ID {
		t.Fatalf("same tenant/key did not replay original run: code=%d id=%s want=%s", code, replayed.ID, first.ID)
	}
	other, code := b.createRun(b.createAgent("idem-b").ID, "shared-key")
	if code != http.StatusCreated || other.ID == first.ID {
		t.Fatalf("idempotency key leaked across tenants: code=%d id=%s first=%s", code, other.ID, first.ID)
	}
}

// Phase 1 Definition of Done: a run receives events and its state can be
// rebuilt from the journal, matching the persisted projection.
func TestJournalRebuildMatchesProjection(t *testing.T) {
	e := newEnv(t)
	e.noWorker = true
	ctx := context.Background()
	run, _ := e.createRun(e.createAgent("rebuild").ID, "")

	token := int64(0)
	steps := []events.Event{
		events.MustNew(events.RunStarted, events.RunStartedPayload{WorkerID: "w1", FencingToken: token}),
	}
	for _, key := range []string{"llm:1", "tool:2"} {
		steps = append(steps,
			events.MustNew(events.StepScheduled, events.StepScheduledPayload{
				StepKey: key, StepID: uuid.Must(uuid.NewV7()), StepType: domain.StepLLMCall, Name: key,
				IdempotencyKey: run.ID.String() + ":" + key,
			}),
			events.MustNew(events.StepStarted, events.StepRefPayload{StepKey: key}),
			events.MustNew(events.StepCompleted, events.StepCompletedPayload{
				StepKey: key, Output: json.RawMessage(`{"ok":true}`), Usage: &events.Usage{CostUSD: 0.0125},
			}),
		)
	}
	// Append one at a time, as a worker would.
	for _, ev := range steps {
		if _, err := st.AppendEvents(ctx, e.tenant, run.ID, &token, []events.Event{ev}); err != nil {
			t.Fatalf("append %s: %v", ev.Type, err)
		}
	}
	if _, err := st.AppendEvents(ctx, e.tenant, run.ID, &token, []events.Event{
		events.MustNew(events.RunCompleted, events.RunCompletedPayload{Output: json.RawMessage(`{"answer":42}`)}),
	}); err != nil {
		t.Fatal(err)
	}

	proj, err := st.GetRun(ctx, e.tenant, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := st.RebuildState(ctx, e.tenant, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if proj.Status != domain.RunCompleted || rebuilt.Status != proj.Status {
		t.Fatalf("status proj=%s rebuilt=%s", proj.Status, rebuilt.Status)
	}
	if proj.StepsCompleted != 2 || rebuilt.StepsCompleted() != 2 || proj.StepsTotal != 2 {
		t.Fatalf("steps proj=%d/%d rebuilt=%d", proj.StepsCompleted, proj.StepsTotal, rebuilt.StepsCompleted())
	}
	if proj.CostUSD != 0.025 || rebuilt.CostUSD != 0.025 {
		t.Fatalf("cost proj=%v rebuilt=%v", proj.CostUSD, rebuilt.CostUSD)
	}
	if proj.LastSequence != rebuilt.LastSequence || proj.LastSequence != 9 {
		t.Fatalf("sequence proj=%d rebuilt=%d", proj.LastSequence, rebuilt.LastSequence)
	}

	stepRows, err := st.ListSteps(ctx, e.tenant, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range stepRows {
		rs := rebuilt.Steps[i]
		if row.Key != rs.Key || row.Status != rs.Status || row.Attempt != rs.Attempt || row.Sequence != rs.Sequence {
			t.Fatalf("step %d projection %+v != rebuilt %+v", i, row, rs)
		}
		var a, b any
		_ = json.Unmarshal(row.Output, &a)
		_ = json.Unmarshal(rs.Output, &b)
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("step %s output mismatch", row.Key)
		}
	}
}

func TestStaleFencingTokenRejected(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	run, _ := e.createRun(e.createAgent("fence").ID, "")
	stale := int64(7)
	_, err := st.AppendEvents(ctx, e.tenant, run.ID, &stale, []events.Event{
		events.MustNew(events.RunStarted, events.RunStartedPayload{WorkerID: "old"}),
	})
	if !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost, got %v", err)
	}
}

func TestInvalidTransitionRejectedAndNothingWritten(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	run, _ := e.createRun(e.createAgent("bad").ID, "")
	_, err := st.AppendEvents(ctx, e.tenant, run.ID, nil, []events.Event{
		events.MustNew(events.RunStarted, events.RunStartedPayload{}),
		events.MustNew(events.RunCompleted, events.RunCompletedPayload{}),
		events.MustNew(events.RunStarted, events.RunStartedPayload{}), // invalid: after terminal
	})
	if !errors.Is(err, events.ErrInvalidEvent) {
		t.Fatalf("expected ErrInvalidEvent, got %v", err)
	}
	evs, _ := st.ListEvents(ctx, e.tenant, run.ID, 0, 0)
	got, _ := st.GetRun(ctx, e.tenant, run.ID)
	if len(evs) != 1 || got.Status != domain.RunPending {
		t.Fatalf("partial write: %d events, status %s", len(evs), got.Status)
	}
}

func TestJournalIsAppendOnly(t *testing.T) {
	e := newEnv(t)
	run, _ := e.createRun(e.createAgent("immut").ID, "")
	_, err := st.Pool.Exec(context.Background(), `UPDATE run_events SET payload = '{}' WHERE run_id = $1`, run.ID)
	if err == nil {
		t.Fatal("run_events update was allowed")
	}
}

func TestCancel(t *testing.T) {
	e := newEnv(t)
	e.noWorker = true
	ctx := context.Background()
	a := e.createAgent("cancel")

	// Pending run: cancelled immediately.
	idle, _ := e.createRun(a.ID, "")
	var out store.Run
	if code := e.do("POST", "/v1/runs/"+idle.ID.String()+"/cancel", nil, nil, &out); code != 202 || out.Status != domain.RunCancelled {
		t.Fatalf("cancel idle: %d %s", code, out.Status)
	}
	if code := e.do("POST", "/v1/runs/"+idle.ID.String()+"/cancel", nil, nil, nil); code != 409 {
		t.Fatalf("cancel terminal: %d", code)
	}

	// Running run: only flagged; the worker finishes the cancellation.
	busy, _ := e.createRun(a.ID, "")
	if _, err := st.AppendEvents(ctx, e.tenant, busy.ID, nil, []events.Event{
		events.MustNew(events.RunStarted, events.RunStartedPayload{}),
	}); err != nil {
		t.Fatal(err)
	}
	e.do("POST", "/v1/runs/"+busy.ID.String()+"/cancel", nil, nil, &out)
	if out.Status != domain.RunRunning || !out.CancelRequested {
		t.Fatalf("cancel running: %s requested=%v", out.Status, out.CancelRequested)
	}
}

func TestListRunsPagination(t *testing.T) {
	e := newEnv(t)
	a := e.createAgent("page")
	for range 5 {
		e.createRun(a.ID, "")
	}
	var page struct {
		Data       []store.Run
		NextCursor *uuid.UUID `json:"next_cursor"`
	}
	e.do("GET", "/v1/runs?limit=3", nil, nil, &page)
	if len(page.Data) != 3 || page.NextCursor == nil {
		t.Fatalf("page 1: %d %v", len(page.Data), page.NextCursor)
	}
	first := page.Data
	page.NextCursor = nil
	e.do("GET", "/v1/runs?limit=3&cursor="+first[2].ID.String(), nil, nil, &page)
	if len(page.Data) != 2 || page.Data[0].ID == first[2].ID {
		t.Fatalf("page 2: %d", len(page.Data))
	}
}

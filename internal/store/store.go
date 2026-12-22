// Package store persists the journal and its projections in PostgreSQL.
// Every journal append and its projection update happen in one transaction.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/llm"
	"github.com/ErnandesCavalheiro/sinuelo/migrations"
)

var (
	ErrNotFound     = errors.New("not found")
	ErrConflict     = errors.New("conflict")
	ErrLeaseLost    = errors.New("lease lost: fencing token is stale")
	ErrUnauthorized = errors.New("unauthorized")
)

type Store struct {
	// Observer, if set, sees every committed journal append.
	Observer Observer
	Pool     *pgxpool.Pool
	states   *stateCache
}

// Open connects a pool. SINUELO_DB_MAX_CONNS caps it; without it pgx uses
// max(4, CPUs) per process, which a few workers and a server can multiply
// past Postgres's max_connections (100 by default). SINUELO_STATE_CACHE_MB
// bounds the run states kept in memory; 0 keeps none.
func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	if v := os.Getenv("SINUELO_DB_MAX_CONNS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 2 {
			return nil, fmt.Errorf("SINUELO_DB_MAX_CONNS=%q: must be a number, at least 2", v)
		}
		cfg.MaxConns = int32(n)
	}
	cacheBytes := DefaultStateCacheBytes
	if v := os.Getenv("SINUELO_STATE_CACHE_MB"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("SINUELO_STATE_CACHE_MB=%q: must be a number, 0 or more", v)
		}
		cacheBytes = n << 20
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return &Store{Pool: pool, states: newStateCache(cacheBytes)}, nil
}

func (s *Store) Close() { s.Pool.Close() }

// Now is the database clock, in UTC. Deadlines and journal times use it:
// it is the one clock every worker and server shares, so a host whose
// clock drifts can't wake a run early or put its events out of order.
func (s *Store) Now(ctx context.Context) (time.Time, error) {
	var t time.Time
	err := s.Pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&t)
	return t.UTC(), err
}

// MigrationStatus reports the database's schema version and the latest one
// this binary ships.
func MigrationStatus(url string) (current, latest uint, dirty bool, err error) {
	entries, err := fs.Glob(migrations.FS, "*.up.sql")
	if err != nil {
		return 0, 0, false, err
	}
	for _, e := range entries {
		var n uint
		if _, err := fmt.Sscanf(e, "%d_", &n); err == nil && n > latest {
			latest = n
		}
	}
	m, err := newMigrate(url)
	if err != nil {
		return 0, latest, false, err
	}
	defer m.Close()
	current, dirty, err = m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		return 0, latest, false, nil
	}
	return current, latest, dirty, err
}

func newMigrate(url string) (*migrate.Migrate, error) {
	src, err := iofs.New(migrations.FS, ".")
	if err != nil {
		return nil, err
	}
	dbURL := url
	for _, p := range []string{"postgres://", "postgresql://"} {
		if strings.HasPrefix(dbURL, p) {
			dbURL = "pgx5://" + strings.TrimPrefix(dbURL, p)
		}
	}
	return migrate.NewWithSourceInstance("iofs", src, dbURL)
}

// Migrate applies all pending migrations.
func Migrate(url string) error {
	m, err := newMigrate(url)
	if err != nil {
		return err
	}
	defer m.Close()
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}
	return nil
}

func newID() uuid.UUID { return uuid.Must(uuid.NewV7()) }

var farFuture = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// ---- Tenants & API keys ----

type Tenant struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) CreateTenant(ctx context.Context, name string) (Tenant, error) {
	t := Tenant{ID: newID(), Name: name}
	err := s.Pool.QueryRow(ctx,
		`INSERT INTO tenants (id, name) VALUES ($1, $2) RETURNING created_at`, t.ID, name).Scan(&t.CreatedAt)
	return t, err
}

func hashKey(plain string) []byte {
	h := sha256.Sum256([]byte(plain))
	return h[:]
}

// CreateAPIKey returns the plaintext key; only its hash is stored.
func (s *Store) CreateAPIKey(ctx context.Context, tenantID uuid.UUID) (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	plain := "sk_" + hex.EncodeToString(buf)
	_, err := s.Pool.Exec(ctx,
		`INSERT INTO api_keys (id, tenant_id, prefix, key_hash) VALUES ($1, $2, $3, $4)`,
		newID(), tenantID, plain[:10], hashKey(plain))
	if err != nil {
		return "", err
	}
	return plain, nil
}

func (s *Store) Authenticate(ctx context.Context, plain string) (uuid.UUID, error) {
	var tenantID uuid.UUID
	err := s.Pool.QueryRow(ctx,
		`SELECT tenant_id FROM api_keys WHERE key_hash = $1 AND revoked_at IS NULL`, hashKey(plain)).Scan(&tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrUnauthorized
	}
	return tenantID, err
}

// ---- Agents ----

type Agent struct {
	ID            uuid.UUID       `json:"id"`
	Name          string          `json:"name"`
	Version       int             `json:"version"`
	Configuration json.RawMessage `json:"configuration"`
	CreatedAt     time.Time       `json:"created_at"`
}

// CreateAgent registers a new version of the named agent (1 if new). If the
// latest version already has the same configuration it is returned as is
// (created=false), so registering on every deploy does not bump versions.
func (s *Store) CreateAgent(ctx context.Context, tenantID uuid.UUID, name string, config json.RawMessage) (Agent, bool, error) {
	a := Agent{ID: newID(), Name: name, Configuration: config}
	created := false
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Serialize version assignment per (tenant, name).
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1::text || '/' || $2))`, tenantID, name); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `
			SELECT id, name, version, configuration, created_at FROM agents
			WHERE tenant_id = $1 AND name = $2 AND configuration = $3::jsonb
				AND version = (SELECT MAX(version) FROM agents WHERE tenant_id = $1 AND name = $2)`,
			tenantID, name, config).Scan(&a.ID, &a.Name, &a.Version, &a.Configuration, &a.CreatedAt)
		if err == nil {
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		created = true
		return tx.QueryRow(ctx, `
			INSERT INTO agents (id, tenant_id, name, version, configuration)
			VALUES ($1, $2, $3,
				COALESCE((SELECT MAX(version) FROM agents WHERE tenant_id = $2 AND name = $3), 0) + 1, $4)
			RETURNING version, created_at`,
			a.ID, tenantID, name, config).Scan(&a.Version, &a.CreatedAt)
	})
	return a, created, err
}

func (s *Store) GetAgent(ctx context.Context, tenantID, id uuid.UUID) (Agent, error) {
	var a Agent
	err := s.Pool.QueryRow(ctx, `
		SELECT id, name, version, configuration, created_at FROM agents
		WHERE tenant_id = $1 AND id = $2`, tenantID, id).
		Scan(&a.ID, &a.Name, &a.Version, &a.Configuration, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

func (s *Store) ListAgents(ctx context.Context, tenantID uuid.UUID, limit int) ([]Agent, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT id, name, version, configuration, created_at FROM agents
		WHERE tenant_id = $1 ORDER BY id DESC LIMIT $2`, tenantID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Agent, error) {
		var a Agent
		err := r.Scan(&a.ID, &a.Name, &a.Version, &a.Configuration, &a.CreatedAt)
		return a, err
	})
}

// ---- Runs ----

type Run struct {
	ID              uuid.UUID        `json:"id"`
	AgentID         uuid.UUID        `json:"agent_id"`
	AgentName       string           `json:"agent_name"`
	AgentVersion    int              `json:"agent_version"`
	Status          domain.RunStatus `json:"status"`
	SuspendReason   *string          `json:"suspend_reason,omitempty"`
	Input           json.RawMessage  `json:"input"`
	Output          json.RawMessage  `json:"output,omitempty"`
	Error           json.RawMessage  `json:"error,omitempty"`
	StepsCompleted  int              `json:"steps_completed"`
	StepsTotal      int              `json:"steps_total"`
	CostUSD         float64          `json:"cost_usd"`
	Limits          events.Limits    `json:"limits"`
	FencingToken    int64            `json:"-"`
	LastSequence    int64            `json:"-"`
	CancelRequested bool             `json:"cancel_requested"`
	CreatedAt       time.Time        `json:"created_at"`
	StartedAt       *time.Time       `json:"started_at,omitempty"`
	CompletedAt     *time.Time       `json:"completed_at,omitempty"`
}

const runColumns = `id, agent_id, (SELECT name FROM agents a WHERE a.id = runs.agent_id), agent_version, status, suspend_reason, input, output, error,
	steps_completed, steps_total, cost_usd::float8, max_steps, max_cost::float8, max_duration_seconds,
	fencing_token, last_event_sequence, cancel_requested_at IS NOT NULL, created_at, started_at, completed_at`

func scanRun(row pgx.Row) (Run, error) {
	var r Run
	err := row.Scan(&r.ID, &r.AgentID, &r.AgentName, &r.AgentVersion, &r.Status, &r.SuspendReason, &r.Input, &r.Output, &r.Error,
		&r.StepsCompleted, &r.StepsTotal, &r.CostUSD, &r.Limits.MaxSteps, &r.Limits.MaxCost, &r.Limits.MaxDurationSeconds,
		&r.FencingToken, &r.LastSequence, &r.CancelRequested, &r.CreatedAt, &r.StartedAt, &r.CompletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

type CreateRunParams struct {
	AgentID        uuid.UUID
	AgentName      string // alternative to AgentID: latest version of the named agent
	Input          json.RawMessage
	Limits         events.Limits
	IdempotencyKey string
}

// CreateRun snapshots the agent config, inserts the run and appends RUN_CREATED.
// With an IdempotencyKey, a repeated call returns the existing run and created=false.
func (s *Store) CreateRun(ctx context.Context, tenantID uuid.UUID, p CreateRunParams) (Run, bool, error) {
	var (
		run     Run
		created bool
	)
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if p.IdempotencyKey != "" {
			existing, err := scanRun(tx.QueryRow(ctx, `SELECT `+runColumns+` FROM runs
				WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, p.IdempotencyKey))
			if err == nil {
				run = existing
				return nil
			}
			if !errors.Is(err, ErrNotFound) {
				return err
			}
		}

		var agentVersion int
		var snapshot json.RawMessage
		var err error
		if p.AgentName != "" {
			err = tx.QueryRow(ctx, `SELECT id, version, configuration FROM agents WHERE tenant_id = $1 AND name = $2
				ORDER BY version DESC LIMIT 1`, tenantID, p.AgentName).Scan(&p.AgentID, &agentVersion, &snapshot)
		} else {
			err = tx.QueryRow(ctx, `SELECT version, configuration FROM agents WHERE tenant_id = $1 AND id = $2`,
				tenantID, p.AgentID).Scan(&agentVersion, &snapshot)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("agent %s%s: %w", p.AgentName, p.AgentID, ErrNotFound)
		}
		if err != nil {
			return err
		}

		if p.Limits.MaxCost != nil {
			if err := llm.CheckCostLimit(snapshot); err != nil {
				return err
			}
		}

		runID := newID()
		var idem *string
		if p.IdempotencyKey != "" {
			idem = &p.IdempotencyKey
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO runs (id, tenant_id, agent_id, agent_version, agent_snapshot, idempotency_key,
				status, input, max_steps, max_cost, max_duration_seconds)
			VALUES ($1, $2, $3, $4, $5, $6, 'PENDING', $7, $8, $9, $10)
			ON CONFLICT (tenant_id, idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING`,
			runID, tenantID, p.AgentID, agentVersion, snapshot, idem, p.Input,
			p.Limits.MaxSteps, p.Limits.MaxCost, p.Limits.MaxDurationSeconds)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// Lost a race with a concurrent request using the same key.
			return errRetryIdempotent
		}

		ev := events.MustNew(events.RunCreated, events.RunCreatedPayload{
			AgentID: p.AgentID, AgentVersion: agentVersion, Input: p.Input, Limits: p.Limits,
			MaxParallelTools: maxParallelTools(snapshot),
		})
		if _, err := s.appendTx(ctx, tx, tenantID, runID, nil, nil, []events.Event{ev}); err != nil {
			return err
		}
		created = true
		run, err = scanRun(tx.QueryRow(ctx, `SELECT `+runColumns+` FROM runs WHERE id = $1`, runID))
		return err
	})
	if errors.Is(err, errRetryIdempotent) {
		return s.CreateRun(ctx, tenantID, p)
	}
	return run, created, err
}

var errRetryIdempotent = errors.New("retry idempotent create")

// maxParallelTools is fixed for a run when it is created, so that an upgrade
// never changes how a run in flight executes its tool calls.
func maxParallelTools(snapshot json.RawMessage) int {
	var cfg struct {
		MaxParallelTools int `json:"max_parallel_tools"`
	}
	if json.Unmarshal(snapshot, &cfg) != nil || cfg.MaxParallelTools <= 0 {
		return events.DefaultMaxParallelTools
	}
	return cfg.MaxParallelTools
}

func (s *Store) GetRun(ctx context.Context, tenantID, id uuid.UUID) (Run, error) {
	return scanRun(s.Pool.QueryRow(ctx, `SELECT `+runColumns+` FROM runs WHERE tenant_id = $1 AND id = $2`, tenantID, id))
}

type ListRunsParams struct {
	Status  domain.RunStatus
	AgentID uuid.UUID
	Before  uuid.UUID // cursor: runs with id < Before (UUIDv7 is time-ordered)
	// IDMatch finds runs from what a person typed: the start of the short id
	// shown in logs (its last 8 hex digits), or the start or end of the full
	// id. Dashes are ignored.
	IDMatch string
	Limit   int
}

func (s *Store) ListRuns(ctx context.Context, tenantID uuid.UUID, p ListRunsParams) ([]Run, error) {
	q := `SELECT ` + runColumns + ` FROM runs WHERE tenant_id = $1`
	args := []any{tenantID}
	if p.IDMatch != "" {
		args = append(args, strings.ToLower(p.IDMatch))
		n := len(args)
		q += fmt.Sprintf(` AND (right(replace(id::text, '-', ''), 8) LIKE $%d || '%%'
			OR replace(id::text, '-', '') LIKE $%d || '%%' OR replace(id::text, '-', '') LIKE '%%' || $%d)`, n, n, n)
	}
	if p.Status != "" {
		args = append(args, p.Status)
		q += fmt.Sprintf(" AND status = $%d", len(args))
	}
	if p.AgentID != uuid.Nil {
		args = append(args, p.AgentID)
		q += fmt.Sprintf(" AND agent_id = $%d", len(args))
	}
	if p.Before != uuid.Nil {
		args = append(args, p.Before)
		q += fmt.Sprintf(" AND id < $%d", len(args))
	}
	args = append(args, p.Limit)
	q += fmt.Sprintf(" ORDER BY id DESC LIMIT $%d", len(args))
	rows, err := s.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Run, error) { return scanRun(r) })
}

// ---- Journal ----

// AppendEvents validates evs against the run's current state and appends them,
// updating the projections in the same transaction. If fencingToken is non-nil
// the append only succeeds while the caller still holds the current lease.
// A caller that already has the run's state should use AppendEventsFrom.
func (s *Store) AppendEvents(ctx context.Context, tenantID, runID uuid.UUID, fencingToken *int64, evs []events.Event) (*events.RunState, error) {
	return s.AppendEventsFrom(ctx, tenantID, runID, fencingToken, nil, evs)
}

// AppendEventsFrom is AppendEvents for a caller that has the run's state as
// of an earlier sequence: only the events after it are read, so the cost of an
// append does not grow with the length of the run. With a nil known state the
// one this store last kept is used, and without one the journal is replayed.
//
// known is never changed. The returned state is a new one, returned only once
// the transaction commits: after an error, including a commit whose outcome is
// unknown, known is still a true prefix of the journal and can be used again.
func (s *Store) AppendEventsFrom(ctx context.Context, tenantID, runID uuid.UUID, fencingToken *int64, known *events.RunState, evs []events.Event) (*events.RunState, error) {
	var state *events.RunState
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		state, err = s.appendTx(ctx, tx, tenantID, runID, fencingToken, known, evs)
		return err
	})
	if err != nil {
		return nil, err
	}
	return state, nil
}

// RunSettledChannel is notified with a run's id when the run ends or its agent
// waits for a message: what GET /v1/runs/{id}?wait_seconds= waits for.
const RunSettledChannel = "sinuelo_runs_settled"

// then, when given, sees the state with evs applied and returns events to
// append after them: a decision that must be made under the run's row lock.
func (s *Store) appendTx(ctx context.Context, tx pgx.Tx, tenantID, runID uuid.UUID, fencingToken *int64, known *events.RunState, evs []events.Event, then ...func(*events.RunState) []events.Event) (*events.RunState, error) {
	var token, last int64
	err := tx.QueryRow(ctx, `SELECT fencing_token, last_event_sequence FROM runs WHERE tenant_id = $1 AND id = $2 FOR UPDATE`,
		tenantID, runID).Scan(&token, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if fencingToken != nil && *fencingToken != token {
		return nil, ErrLeaseLost
	}

	state, err := s.currentState(ctx, tx, tenantID, runID, last, known)
	if err != nil {
		return nil, err
	}

	// Event times come from the database clock, read after the run is
	// locked: it is the one clock every process shares, so a run's times
	// stay consistent (and in order) when workers on other machines drift.
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return nil, err
	}
	now = now.UTC()
	var appended []events.Event
	for i := 0; ; i++ {
		if i == len(evs) {
			if len(then) == 0 {
				break
			}
			evs = append(slices.Clip(evs), then[0](state)...)
			then = then[1:]
			i--
			continue
		}
		e := evs[i]
		e.RunID = runID
		e.Sequence = state.LastSequence + 1
		e.Payload = events.Storable(e.Payload)
		// The state is built from what the journal stored, not from what was
		// sent: jsonb rewrites key order and spacing. A state kept across
		// appends must be byte for byte what a replay gives, or the model
		// conversation changes with whoever rebuilt it, and the provider's
		// prompt cache misses.
		if err := tx.QueryRow(ctx, `
			INSERT INTO run_events (tenant_id, run_id, sequence, event_type, payload, created_at)
			VALUES ($1, $2, $3, $4, $5, $6)
			RETURNING id, payload, created_at`,
			tenantID, runID, e.Sequence, e.Type, e.Payload, now).Scan(&e.ID, &e.Payload, &e.CreatedAt); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return nil, fmt.Errorf("%w: concurrent append", ErrConflict)
			}
			return nil, err
		}
		if err := state.Apply(e); err != nil {
			return nil, err // rolls the insert back
		}
		appended = append(appended, e)
	}

	if err := writeProjection(ctx, tx, tenantID, state); err != nil {
		return nil, err
	}
	if len(appended) > 0 {
		if state.Status.Terminal() || state.Status == domain.RunWaiting && state.SuspendReason == events.WaitingForMessage {
			// Sent on commit. Only for the ends a client can wait for, so a
			// step does not pay for it.
			if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, RunSettledChannel, runID.String()); err != nil {
				return nil, err
			}
		}
		recordAppend(ctx, Appended{TenantID: tenantID, State: state, Events: appended})
	}
	return state, nil
}

// currentState is the run's state at its last event, last. The caller holds
// the run's row lock. With an earlier state only the events after it are read,
// on a copy: other writers (cancel, approvals, messages, tool results) may
// have appended since. The earlier state is the caller's known, or else the
// one this store kept.
func (s *Store) currentState(ctx context.Context, tx pgx.Tx, tenantID, runID uuid.UUID, last int64, known *events.RunState) (*events.RunState, error) {
	if known != nil && known.RunID == runID && known.LastSequence <= last {
		state := known.Clone()
		if state.LastSequence == last && last > 0 {
			return state, nil
		}
		journal, err := loadEvents(ctx, tx, tenantID, runID, state.LastSequence, 0)
		if err != nil {
			return nil, err
		}
		return state, replay(state, journal)
	}

	if state, eventID := s.states.get(tenantID, runID); state != nil && state.LastSequence <= last {
		// Read from the last event it has, to check that it is still there.
		journal, err := loadEvents(ctx, tx, tenantID, runID, state.LastSequence-1, 0)
		if err != nil {
			return nil, err
		}
		if len(journal) > 0 && journal[0].ID == eventID && journal[0].Sequence == state.LastSequence {
			return state, replay(state, journal[1:])
		}
		s.states.drop(runID)
	}

	journal, err := loadEvents(ctx, tx, tenantID, runID, 0, 0)
	if err != nil {
		return nil, err
	}
	state := events.NewRunState(runID)
	return state, replay(state, journal)
}

// replay applies journaled events to state.
func replay(state *events.RunState, journal []events.Event) error {
	for _, e := range journal {
		if err := state.Apply(e); err != nil {
			return fmt.Errorf("corrupt journal for run %s: %w", state.RunID, err)
		}
	}
	state.ClearDirty() // their writers already projected them
	return nil
}

func writeProjection(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, st *events.RunState) error {
	var errJSON json.RawMessage
	if st.Error != nil {
		errJSON, _ = json.Marshal(st.Error)
	}
	var reason *string
	if st.SuspendReason != "" {
		reason = &st.SuspendReason
	}
	// nil means "now" by the database clock: queue eligibility is always
	// compared against NOW(), so app-server clock skew cannot delay a run.
	var availableAt *time.Time
	if st.Status == domain.RunWaiting {
		// Without a timer the run waits for an external event (e.g. a tool
		// result), so the reaper must not resume it on its own.
		availableAt = &farFuture
		if st.WaitUntil != nil {
			availableAt = st.WaitUntil
		}
	}
	_, err := tx.Exec(ctx, `
		UPDATE runs SET
			status = $2, suspend_reason = $3, output = $4, error = $5,
			steps_completed = $6, steps_total = $7, cost_usd = $8,
			last_event_sequence = $9, started_at = $10, completed_at = $11,
			available_at = CASE WHEN status <> $2 THEN COALESCE($12::timestamptz, NOW()) ELSE available_at END,
			cancel_requested_at = CASE WHEN $13 THEN COALESCE(cancel_requested_at, NOW()) ELSE NULL END,
			max_steps = $14, max_cost = $15, max_duration_seconds = $16,
			lease_owner = CASE WHEN $2 = 'RUNNING' THEN lease_owner ELSE NULL END,
			lease_expires_at = CASE WHEN $2 = 'RUNNING' THEN lease_expires_at ELSE NULL END,
			updated_at = NOW()
		WHERE id = $1`,
		st.RunID, st.Status, reason, st.Output, errJSON,
		st.StepsCompleted(), len(st.Steps), st.CostUSD,
		st.LastSequence, st.StartedAt, st.CompletedAt, availableAt, st.CancelRequested,
		st.Limits.MaxSteps, st.Limits.MaxCost, st.Limits.MaxDurationSeconds)
	if err != nil {
		return fmt.Errorf("update run projection: %w", err)
	}

	for _, step := range st.DirtySteps() {
		var stepErr json.RawMessage
		if step.Error != nil {
			stepErr, _ = json.Marshal(step.Error)
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO steps (id, tenant_id, run_id, step_key, sequence, type, name, status, input, output, error,
				attempt, idempotency_key, created_at, started_at, completed_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
			ON CONFLICT (run_id, step_key) DO UPDATE SET
				status = EXCLUDED.status, output = EXCLUDED.output, error = EXCLUDED.error,
				attempt = EXCLUDED.attempt, started_at = EXCLUDED.started_at, completed_at = EXCLUDED.completed_at`,
			step.ID, tenantID, st.RunID, step.Key, step.Sequence, step.Type, step.Name, step.Status,
			step.Input, step.Output, stepErr, step.Attempt, step.IdempotencyKey,
			step.CreatedAt, step.StartedAt, step.CompletedAt)
		if err != nil {
			return fmt.Errorf("upsert step %s: %w", step.Key, err)
		}
	}
	for _, step := range st.DirtySteps() {
		ap := step.Approval
		if ap == nil {
			continue
		}
		var comment, by *string
		if ap.Comment != "" {
			comment = &ap.Comment
		}
		if ap.DecidedBy != "" {
			by = &ap.DecidedBy
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO approvals (id, tenant_id, run_id, step_key, tool, input, status, comment, decided_by, created_at, decided_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (run_id, step_key) DO UPDATE SET
				status = EXCLUDED.status, comment = EXCLUDED.comment, decided_by = EXCLUDED.decided_by, decided_at = EXCLUDED.decided_at`,
			ap.ID, tenantID, st.RunID, step.Key, ap.Tool, ap.Input, ap.Status, comment, by, ap.CreatedAt, ap.DecidedAt)
		if err != nil {
			return fmt.Errorf("upsert approval %s: %w", step.Key, err)
		}
	}
	if st.Status.Terminal() {
		if _, err := tx.Exec(ctx, `UPDATE tasks SET status = 'CANCELLED', updated_at = NOW()
			WHERE run_id = $1 AND status IN ('PENDING','RUNNING')`, st.RunID); err != nil {
			return fmt.Errorf("cancel open tasks: %w", err)
		}
	}
	st.ClearDirty()
	return nil
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func loadEvents(ctx context.Context, q querier, tenantID, runID uuid.UUID, after int64, limit int) ([]events.Event, error) {
	sql := `SELECT id, run_id, sequence, event_type, payload, created_at FROM run_events
		WHERE tenant_id = $1 AND run_id = $2 AND sequence > $3 ORDER BY sequence`
	args := []any{tenantID, runID, after}
	if limit > 0 {
		sql += " LIMIT $4"
		args = append(args, limit)
	}
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (events.Event, error) {
		var e events.Event
		err := r.Scan(&e.ID, &e.RunID, &e.Sequence, &e.Type, &e.Payload, &e.CreatedAt)
		return e, err
	})
}

// LastSequenceOf is the sequence of the run's last event of one of types, up
// to upTo; 0 if there is none.
func (s *Store) LastSequenceOf(ctx context.Context, tenantID, runID uuid.UUID, upTo int64, types []events.Type) (int64, error) {
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = string(t)
	}
	var seq int64
	err := s.Pool.QueryRow(ctx, `SELECT COALESCE(MAX(sequence), 0) FROM run_events
		WHERE tenant_id = $1 AND run_id = $2 AND sequence <= $3 AND event_type = ANY($4)`,
		tenantID, runID, upTo, names).Scan(&seq)
	return seq, err
}

// ListEvents returns journal entries with sequence > after.
func (s *Store) ListEvents(ctx context.Context, tenantID, runID uuid.UUID, after int64, limit int) ([]events.Event, error) {
	if _, err := s.GetRun(ctx, tenantID, runID); err != nil {
		return nil, err
	}
	return loadEvents(ctx, s.Pool, tenantID, runID, after, limit)
}

// Refresh returns known brought up to the end of the journal, without locking
// the run: what other writers recorded since. It returns known itself when
// there is nothing new.
func (s *Store) Refresh(ctx context.Context, tenantID uuid.UUID, known *events.RunState) (*events.RunState, error) {
	evs, err := loadEvents(ctx, s.Pool, tenantID, known.RunID, known.LastSequence, 0)
	if err != nil || len(evs) == 0 {
		return known, err
	}
	state := known.Clone()
	for _, e := range evs {
		if err := state.Apply(e); err != nil {
			return known, fmt.Errorf("corrupt journal for run %s: %w", known.RunID, err)
		}
	}
	state.ClearDirty()
	return state, nil
}

// RebuildState reduces the full journal; used for verification and recovery.
func (s *Store) RebuildState(ctx context.Context, tenantID, runID uuid.UUID) (*events.RunState, error) {
	evs, err := s.ListEvents(ctx, tenantID, runID, 0, 0)
	if err != nil {
		return nil, err
	}
	return events.Reduce(runID, evs)
}

type Step struct {
	ID             uuid.UUID         `json:"id"`
	Key            string            `json:"step_key"`
	Sequence       int               `json:"sequence"`
	Type           domain.StepType   `json:"type"`
	Name           string            `json:"name"`
	Status         domain.StepStatus `json:"status"`
	Input          json.RawMessage   `json:"input,omitempty"`
	Output         json.RawMessage   `json:"output,omitempty"`
	Error          json.RawMessage   `json:"error,omitempty"`
	Attempt        int               `json:"attempt"`
	IdempotencyKey string            `json:"idempotency_key"`
	CreatedAt      time.Time         `json:"created_at"`
	StartedAt      *time.Time        `json:"started_at,omitempty"`
	CompletedAt    *time.Time        `json:"completed_at,omitempty"`
}

func (s *Store) ListSteps(ctx context.Context, tenantID, runID uuid.UUID) ([]Step, error) {
	if _, err := s.GetRun(ctx, tenantID, runID); err != nil {
		return nil, err
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT id, step_key, sequence, type, name, status, input, output, error, attempt, idempotency_key,
			created_at, started_at, completed_at
		FROM steps WHERE tenant_id = $1 AND run_id = $2 ORDER BY sequence`, tenantID, runID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Step, error) {
		var st Step
		err := r.Scan(&st.ID, &st.Key, &st.Sequence, &st.Type, &st.Name, &st.Status, &st.Input, &st.Output,
			&st.Error, &st.Attempt, &st.IdempotencyKey, &st.CreatedAt, &st.StartedAt, &st.CompletedAt)
		return st, err
	})
}

// RequestCancel cancels idle runs immediately and flags running ones for
// cooperative cancellation by their worker (D9).
func (s *Store) RequestCancel(ctx context.Context, tenantID, runID uuid.UUID, reason string) (Run, error) {
	err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var status domain.RunStatus
		var requested bool
		err := tx.QueryRow(ctx, `SELECT status, cancel_requested_at IS NOT NULL FROM runs
			WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, runID).Scan(&status, &requested)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var ev events.Event
		switch {
		case status.Terminal():
			return fmt.Errorf("%w: run is %s", ErrConflict, status)
		case status == domain.RunRunning:
			if requested {
				return nil
			}
			ev = events.MustNew(events.RunCancelRequested, events.ReasonPayload{Reason: reason})
		default:
			ev = events.MustNew(events.RunCancelled, events.ReasonPayload{Reason: reason})
		}
		_, err = s.appendTx(ctx, tx, tenantID, runID, nil, nil, []events.Event{ev})
		return err
	})
	if err != nil {
		return Run{}, err
	}
	return s.GetRun(ctx, tenantID, runID)
}

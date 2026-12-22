// Package worker runs a pool of executions: it claims runs, keeps their
// leases alive, reaps expired leases and shuts down gracefully.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/deltas"
	"github.com/ErnandesCavalheiro/sinuelo/internal/engine"
	"github.com/ErnandesCavalheiro/sinuelo/internal/retry"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

type Config struct {
	ID                string
	Concurrency       int
	PollInterval      time.Duration // initial idle poll; doubles up to MaxPollInterval
	MaxPollInterval   time.Duration
	LeaseDuration     time.Duration
	HeartbeatInterval time.Duration
	ReaperInterval    time.Duration
	ShutdownGrace     time.Duration // time in-flight runs get to finish on shutdown
	// ErrorRetry spaces out the executions of a run that keeps ending in an
	// unexpected error, and limits them. Zero MaxAttempts means the default.
	ErrorRetry retry.Policy
	// NoStreaming asks the model provider for whole replies, for servers that
	// cannot stream. Clients then see each reply at once, when it is complete.
	NoStreaming bool
}

// defaultErrorRetry gives up after about 4 minutes. That is longer than a
// step's retries: these errors come from the runtime or its database, and
// giving up needs a person.
var defaultErrorRetry = retry.Policy{MaxAttempts: 10, InitialInterval: time.Second, MaxInterval: time.Minute,
	Multiplier: 2, RandomizationFactor: 0.2}

func (c Config) WithDefaults() Config {
	if c.ID == "" {
		host, _ := os.Hostname()
		c.ID = host + "-" + uuid.NewString()[:8]
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	if c.Concurrency <= 0 {
		// A run mostly waits for the model and costs little meanwhile.
		c.Concurrency = 100
	}
	def(&c.PollInterval, 500*time.Millisecond)
	def(&c.MaxPollInterval, 5*time.Second)
	def(&c.LeaseDuration, 30*time.Second)
	// A third of the lease: two heartbeats can be lost before it expires.
	def(&c.HeartbeatInterval, c.LeaseDuration/3)
	def(&c.ReaperInterval, 5*time.Second)
	def(&c.ShutdownGrace, 20*time.Second)
	if c.ErrorRetry.MaxAttempts <= 0 {
		c.ErrorRetry = defaultErrorRetry
	}
	return c
}

var (
	errShutdown = errors.New("worker shutting down")
	errKilled   = errors.New("worker killed")
)

type Worker struct {
	cfg    Config
	store  *store.Store
	engine *engine.Engine
	log    *slog.Logger

	// killCtx parents every execution; Kill cancels it to simulate a crash.
	killCtx  context.Context
	kill     context.CancelCauseFunc
	active   atomic.Int64
	mu       sync.Mutex
	inflight map[uuid.UUID]context.CancelCauseFunc
	wake     chan struct{}
	deltas   *deltas.Publisher
}

func New(cfg Config, st *store.Store, eng *engine.Engine, log *slog.Logger) *Worker {
	cfg = cfg.WithDefaults()
	killCtx, kill := context.WithCancelCause(context.Background())
	// Model replies are published as they are written, on a copy of the
	// engine so that each worker has its own.
	pub := deltas.NewPublisher(st.Pool, log)
	own := *eng
	if !cfg.NoStreaming {
		own.Deltas = pub
	}
	return &Worker{
		deltas: pub,
		cfg:    cfg, store: st, engine: &own, log: log.With("worker_id", cfg.ID),
		killCtx: killCtx, kill: kill,
		inflight: map[uuid.UUID]context.CancelCauseFunc{},
		wake:     make(chan struct{}, 1),
	}
}

func (w *Worker) ID() string { return w.cfg.ID }

// Kill stops the worker abruptly, like kill -9: no journal writes, no lease
// release. Used by failure-injection tests.
func (w *Worker) Kill() { w.kill(errKilled) }

func (w *Worker) killed() bool { return w.killCtx.Err() != nil }

// Run blocks until ctx is cancelled (graceful) or Kill is called.
func (w *Worker) Run(ctx context.Context) error {
	host, _ := os.Hostname()
	if err := w.store.RegisterWorker(ctx, w.cfg.ID, host, w.cfg.Concurrency); err != nil {
		return err
	}
	w.log.Info("worker started", "concurrency", w.cfg.Concurrency, "lease", w.cfg.LeaseDuration)

	// Background loops stop on graceful shutdown or kill.
	bgCtx, stopBg := context.WithCancel(ctx)
	go func() {
		select {
		case <-w.killCtx.Done():
			stopBg()
		case <-bgCtx.Done():
		}
	}()
	var bg sync.WaitGroup
	for _, loop := range []func(context.Context){w.listen, w.reapLoop, w.registryLoop, w.deltas.Run} {
		bg.Add(1)
		go func() { defer bg.Done(); loop(bgCtx) }()
	}

	slots := make(chan struct{}, w.cfg.Concurrency)
	var runs sync.WaitGroup
	backoff := w.cfg.PollInterval

claimLoop:
	for {
		select {
		case slots <- struct{}{}:
		case <-bgCtx.Done():
			break claimLoop
		}
		lease, err := w.store.ClaimRun(bgCtx, w.cfg.ID, w.cfg.LeaseDuration)
		if errors.Is(err, store.ErrRunUnusable) {
			<-slots
			w.log.Error("claim failed", "err", err)
			continue // the run is out of the way: try the next one now
		}
		if err != nil || lease == nil {
			<-slots
			if err != nil && bgCtx.Err() == nil {
				w.logDBError("claim failed", err)
			}
			if !w.idle(bgCtx, backoff) {
				break claimLoop
			}
			backoff = min(backoff*2, w.cfg.MaxPollInterval)
			continue
		}
		backoff = w.cfg.PollInterval
		runs.Add(1)
		go func() {
			defer runs.Done()
			defer func() { <-slots }()
			w.execute(lease)
		}()
	}

	if !w.killed() {
		w.drain(&runs)
		_ = w.store.StopWorker(context.Background(), w.cfg.ID)
		w.log.Info("worker stopped")
	} else {
		runs.Wait()
	}
	stopBg()
	bg.Wait()
	return nil
}

// idle waits for a NOTIFY, the poll backoff, or shutdown. False means stop.
func (w *Worker) idle(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-w.wake:
	case <-t.C:
	}
	return true
}

// drain gives in-flight runs ShutdownGrace to finish, then interrupts them;
// interrupted runs are released back to the queue by execute.
func (w *Worker) drain(runs *sync.WaitGroup) {
	done := make(chan struct{})
	go func() { runs.Wait(); close(done) }()
	if n := w.active.Load(); n > 0 {
		w.log.Info("draining in-flight runs", "count", n, "grace", w.cfg.ShutdownGrace)
	}
	select {
	case <-done:
		return
	case <-time.After(w.cfg.ShutdownGrace):
	}
	w.mu.Lock()
	for _, cancel := range w.inflight {
		cancel(errShutdown)
	}
	w.mu.Unlock()
	<-done
}

func (w *Worker) execute(lease *store.Lease) {
	w.active.Add(1)
	defer w.active.Add(-1)
	log := w.log.With("run_id", lease.RunID, "fencing_token", lease.Token)

	ctx, cancel := context.WithCancelCause(w.killCtx)
	defer cancel(nil)
	w.mu.Lock()
	w.inflight[lease.RunID] = cancel
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		delete(w.inflight, lease.RunID)
		w.mu.Unlock()
	}()

	hbDone := make(chan struct{})
	go func() { defer close(hbDone); w.heartbeat(ctx, cancel, lease) }()

	err := w.engine.Execute(ctx, lease)
	cancel(nil)
	<-hbDone

	switch {
	case err == nil:
	case w.killed():
		// Crash simulation: leave everything as-is for the reaper.
	case errors.Is(err, store.ErrLeaseLost):
		log.Warn("lease lost; abandoning run")
	default:
		// Give the run up now instead of waiting for lease expiry.
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rcancel()
		var rerr error
		if errors.Is(err, errShutdown) {
			// Nothing is wrong with the run: another worker can take it at once.
			rerr = w.store.ReleaseRun(rctx, lease, "worker_shutdown")
		} else {
			log.Error("execution failed", "err", err)
			rerr = w.store.ParkFailedRun(rctx, lease, err, w.cfg.ErrorRetry)
		}
		if rerr != nil && !errors.Is(rerr, store.ErrLeaseLost) {
			log.Error("release failed; reaper will recover the run", "err", rerr)
		}
	}
}

// heartbeat renews the lease until ctx ends. It cancels the execution when
// the lease is lost or the user asked to cancel the run.
func (w *Worker) heartbeat(ctx context.Context, cancel context.CancelCauseFunc, lease *store.Lease) {
	t := time.NewTicker(w.cfg.HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cancelRequested, err := w.store.RenewLease(ctx, lease, w.cfg.LeaseDuration)
		switch {
		case errors.Is(err, store.ErrLeaseLost):
			cancel(store.ErrLeaseLost)
			return
		case err != nil:
			if ctx.Err() != nil {
				return
			}
			w.log.Warn("lease renewal failed", "run_id", lease.RunID, "err", err)
			if time.Now().After(lease.ExpiresAt) {
				// We can no longer prove ownership; stop before someone else takes over.
				cancel(store.ErrLeaseLost)
				return
			}
		case cancelRequested:
			cancel(engine.ErrCancelRequested)
			return
		}
	}
}

func (w *Worker) reapLoop(ctx context.Context) {
	t := time.NewTicker(w.cfg.ReaperInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		stats, err := w.store.Reap(ctx, 100)
		if err != nil {
			if ctx.Err() == nil {
				w.logDBError("reaper failed", err)
			}
			continue
		}
		for _, err := range stats.Unusable {
			w.log.Error("run put aside: its journal cannot be replayed", "err", err)
		}
		if stats.Recovered > 0 || stats.Resumed > 0 || stats.TasksExpired > 0 {
			w.log.Debug("reaper pass", "recovered", stats.Recovered, "resumed", stats.Resumed, "tasks_expired", stats.TasksExpired)
		}
	}
}

func (w *Worker) registryLoop(ctx context.Context) {
	t := time.NewTicker(w.cfg.HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = w.store.WorkerHeartbeat(ctx, w.cfg.ID, int(w.active.Load()))
		}
	}
}

// listen turns NOTIFY sinuelo_runs_pending into wake-ups for the claim loop.
func (w *Worker) listen(ctx context.Context) {
	for ctx.Err() == nil {
		if err := w.listenOnce(ctx); err != nil && ctx.Err() == nil {
			w.log.Warn("listen connection lost; retrying", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
}

func (w *Worker) listenOnce(ctx context.Context) error {
	conn, err := w.store.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN sinuelo_runs_pending; LISTEN "+deltas.WatchChannel); err != nil {
		return err
	}
	defer func() {
		// Leave the pooled connection clean.
		_, _ = conn.Exec(context.Background(), "UNLISTEN *")
	}()
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if n.Channel == deltas.WatchChannel {
			w.deltas.Watch(n.Payload)
			continue
		}
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

// logDBError logs a database outage as a warning (the worker retries on its
// own) and anything else as an error.
func (w *Worker) logDBError(msg string, err error) {
	if store.Unavailable(err) {
		w.log.Warn("database unavailable; retrying", "during", msg, "err", err)
		return
	}
	w.log.Error(msg, "err", err)
}

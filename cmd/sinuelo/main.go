// Command sinuelo is the single runtime binary: server, worker, dev, migrate, tenant.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/agent"
	"github.com/ErnandesCavalheiro/sinuelo/internal/api"
	"github.com/ErnandesCavalheiro/sinuelo/internal/engine"
	"github.com/ErnandesCavalheiro/sinuelo/internal/llm"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
	"github.com/ErnandesCavalheiro/sinuelo/internal/worker"
)

const usage = `usage: sinuelo <command> [flags]

commands:
  server          run the HTTP API (runs migrations first)
  worker          run a worker that executes runs
  dev             run server and worker in one process
  migrate         apply database migrations
  tenant create   create a tenant and print its API key

env:
  SINUELO_DATABASE_URL  postgres URL (default postgres://sinuelo:sinuelo@localhost:55432/sinuelo?sslmode=disable)
  SINUELO_HTTP_ADDR     listen address (default :8090)
  SINUELO_WORKER_ID, SINUELO_WORKER_CONCURRENCY (10), SINUELO_LEASE_DURATION (30s),
  SINUELO_HEARTBEAT_INTERVAL (10s), SINUELO_POLL_INTERVAL (500ms), SINUELO_SHUTDOWN_GRACE (20s),
  SINUELO_TASK_LEASE (30s, tool worker lease between heartbeats)
  ANTHROPIC_API_KEY, ANTHROPIC_BASE_URL, OPENAI_API_KEY, OPENAI_BASE_URL  (worker: model providers)
`

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	dbURL := env("SINUELO_DATABASE_URL", "postgres://sinuelo:sinuelo@localhost:55432/sinuelo?sslmode=disable")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "migrate":
		err = store.Migrate(dbURL)
	case "server", "worker", "dev":
		err = runtime(ctx, logger, dbURL, os.Args[1])
	case "tenant":
		err = tenantCmd(ctx, dbURL, os.Args[2:])
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		logger.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func envDuration(key string, def time.Duration) time.Duration {
	d, err := time.ParseDuration(os.Getenv(key))
	if err != nil {
		return def
	}
	return d
}

func runtime(ctx context.Context, logger *slog.Logger, dbURL, mode string) error {
	if err := store.Migrate(dbURL); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	st, err := store.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer st.Close()

	var (
		wg   sync.WaitGroup
		errs = make(chan error, 2)
	)
	start := func(f func() error) {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- f() }()
	}
	if mode == "server" || mode == "dev" {
		start(func() error { return runServer(ctx, logger, st) })
	}
	if mode == "worker" || mode == "dev" {
		start(func() error { return runWorker(ctx, logger, st) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func runWorker(ctx context.Context, logger *slog.Logger, st *store.Store) error {
	conc, _ := strconv.Atoi(os.Getenv("SINUELO_WORKER_CONCURRENCY"))
	cfg := worker.Config{
		ID:                os.Getenv("SINUELO_WORKER_ID"),
		Concurrency:       conc,
		PollInterval:      envDuration("SINUELO_POLL_INTERVAL", 0),
		LeaseDuration:     envDuration("SINUELO_LEASE_DURATION", 0),
		HeartbeatInterval: envDuration("SINUELO_HEARTBEAT_INTERVAL", 0),
		ShutdownGrace:     envDuration("SINUELO_SHUTDOWN_GRACE", 0),
	}
	eng := &engine.Engine{Store: st, Agents: agent.NewRegistry(
		llm.NewAnthropic(os.Getenv("ANTHROPIC_API_KEY"), os.Getenv("ANTHROPIC_BASE_URL")),
		llm.NewOpenAI(os.Getenv("OPENAI_API_KEY"), os.Getenv("OPENAI_BASE_URL")),
	), Logger: logger}
	return worker.New(cfg, st, eng, logger).Run(ctx)
}

func runServer(ctx context.Context, logger *slog.Logger, st *store.Store) error {
	srv := &http.Server{
		Addr:              env("SINUELO_HTTP_ADDR", ":8090"),
		Handler:           (&api.Server{Store: st, Logger: logger, TaskLease: envDuration("SINUELO_TASK_LEASE", 0)}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	logger.Info("server listening", "addr", srv.Addr)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	logger.Info("server stopped")
	return nil
}

func tenantCmd(ctx context.Context, dbURL string, args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return errors.New("usage: sinuelo tenant create --name NAME")
	}
	fs := flag.NewFlagSet("tenant create", flag.ExitOnError)
	name := fs.String("name", "default", "tenant name")
	_ = fs.Parse(args[1:])

	if err := store.Migrate(dbURL); err != nil {
		return err
	}
	st, err := store.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer st.Close()
	t, err := st.CreateTenant(ctx, *name)
	if err != nil {
		return err
	}
	key, err := st.CreateAPIKey(ctx, t.ID)
	if err != nil {
		return err
	}
	fmt.Printf("tenant_id: %s\napi_key:   %s\n(store the key now; it is not shown again)\n", t.ID, key)
	return nil
}

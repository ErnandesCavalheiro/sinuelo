package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ErnandesCavalheiro/sinuelo/internal/agent"
	"github.com/ErnandesCavalheiro/sinuelo/internal/api"
	"github.com/ErnandesCavalheiro/sinuelo/internal/engine"
	"github.com/ErnandesCavalheiro/sinuelo/internal/llm"
	"github.com/ErnandesCavalheiro/sinuelo/internal/logx"
	"github.com/ErnandesCavalheiro/sinuelo/internal/observe"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
	"github.com/ErnandesCavalheiro/sinuelo/internal/tools"
	webui "github.com/ErnandesCavalheiro/sinuelo/internal/ui"
	"github.com/ErnandesCavalheiro/sinuelo/internal/worker"
)

const defaultDB = "postgres://sinuelo:sinuelo@localhost:55432/sinuelo?sslmode=disable"

func dbURL() string { return env("SINUELO_DATABASE_URL", defaultDB) }

func init() {
	register(&command{name: "dev", group: "Run Sinuelo", summary: "API + worker in one process, for local development",
		help: `Starts the HTTP API and a worker together, applies migrations, and makes sure
there is a local API key: it creates a "dev" tenant on first start and saves its
key to .sinuelo/dev.json, which the CLI and the Python SDK read automatically.

Stop with Ctrl+C: in-flight steps get SINUELO_SHUTDOWN_GRACE to finish, then their
runs are handed back to the queue. Press Ctrl+C again to stop immediately.`,
		run: func(args []string) error { return runtimeCmd("dev", args) }})
	register(&command{name: "server", group: "Run Sinuelo", summary: "run the HTTP API",
		run: func(args []string) error { return runtimeCmd("server", args) }})
	register(&command{name: "worker", group: "Run Sinuelo", summary: "run a worker that executes runs",
		help: `Workers claim runs from Postgres, execute their steps and hand them back if
they stop. Run as many as you like, on as many machines as you like.`,
		run: func(args []string) error { return runtimeCmd("worker", args) }})
	register(&command{name: "migrate", group: "Admin", summary: "apply database migrations",
		run: func(args []string) error {
			u := newUI()
			if _, err := flagsParse(flags(u, "migrate"), args); err != nil {
				return err
			}
			if err := store.Migrate(dbURL()); err != nil {
				return dbError(err)
			}
			cur, _, _, _ := store.MigrationStatus(dbURL())
			u.printf("%s database at schema version %d\n", u.green("✓"), cur)
			return nil
		}})
	register(&command{name: "tenant", group: "Admin", args: "create --name NAME", summary: "create a tenant and print its API key",
		run: tenantCmd})
}

// shutdownContext is cancelled on the first Ctrl+C / SIGTERM; a second one exits at once.
func shutdownContext(u *ui) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		fmt.Fprintf(os.Stderr, "\n%s\n", u.dim("stopping… finishing in-flight steps (Ctrl+C again to force)"))
		cancel()
		<-sig
		fmt.Fprintln(os.Stderr, u.yel("forced stop; unfinished runs will be recovered by other workers"))
		os.Exit(130)
	}()
	return ctx, func() { signal.Stop(sig); cancel() }
}

func runtimeCmd(mode string, args []string) error {
	u := newUI()
	if _, err := flagsParse(flags(u, mode), args); err != nil {
		return err
	}
	ctx, stop := shutdownContext(u)
	defer stop()

	runServer, runWorker := mode != "worker", mode != "server"
	var toolPolicy *tools.Policy
	if runWorker {
		// Before anything else: a mistake here must stop the start, not
		// surface later as a failed tool call.
		p, err := tools.ParsePolicy(os.Getenv(tools.ToolEnvVar), os.Getenv(tools.AllowedHostsVar))
		if err != nil {
			return userError{msg: err.Error(), hints: []string{"see `sinuelo help env`"}}
		}
		toolPolicy = p
	}

	logOpts := logx.FromEnv()
	logger := logx.New(os.Stdout, logOpts)
	pretty := logOpts.Pretty(os.Stdout)

	db := dbURL()
	if err := store.Migrate(db); err != nil {
		return dbError(err)
	}
	st, err := store.Open(ctx, db)
	if err != nil {
		return dbError(err)
	}
	defer st.Close()

	obs := &observe.Observer{Log: logger, Store: st}
	tel, err := setupTelemetry(ctx, logger, st, obs, mode)
	if err != nil {
		return err
	}
	defer tel.shutdown()
	obs.Attach()
	tel.serveMetrics(ctx, logger)

	addr := env("SINUELO_HTTP_ADDR", ":8090")
	if runServer {
		if err := portFree(addr); err != nil {
			return err
		}
	}
	var dev *devCreds
	if mode == "dev" {
		c, err := ensureDevCreds(ctx, st, addr)
		if err != nil {
			return err
		}
		dev = &c
	}

	wcfg := workerConfig(mode)
	if pretty {
		banner(u, mode, db, addr, wcfg, dev, tel)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	if runServer {
		wg.Add(1)
		devKey := ""
		if dev != nil {
			devKey = dev.APIKey
		}
		go func() { defer wg.Done(); errs <- serve(ctx, logger, st, addr, tel, devKey) }()
	}
	if runWorker {
		wg.Add(1)
		go func() {
			defer wg.Done()
			eng := &engine.Engine{Store: st, Agents: agent.NewRegistry(
				llm.NewAnthropic(os.Getenv("ANTHROPIC_API_KEY"), os.Getenv("ANTHROPIC_BASE_URL")),
				llm.NewOpenAI(os.Getenv("OPENAI_API_KEY"), os.Getenv("OPENAI_BASE_URL")),
			).WithToolPolicy(toolPolicy), Logger: logger}
			errs <- worker.New(wcfg, st, eng, logger).Run(ctx)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	if pretty {
		fmt.Fprintln(os.Stderr, u.dim("stopped."))
	}
	return nil
}

// uiEnabled: the web UI is on unless SINUELO_UI=off.
func uiEnabled() bool { return !strings.EqualFold(os.Getenv("SINUELO_UI"), "off") }

func workerConfig(mode string) worker.Config {
	conc, _ := strconv.Atoi(os.Getenv("SINUELO_WORKER_CONCURRENCY"))
	lease := time.Duration(0) // the worker's default
	if mode == "dev" {
		// Locally, a killed worker should be noticed in seconds: the lease is
		// how long recovery waits. Production keeps the longer default.
		lease = 10 * time.Second
	}
	return worker.Config{
		ID:                os.Getenv("SINUELO_WORKER_ID"),
		Concurrency:       conc,
		PollInterval:      envDuration("SINUELO_POLL_INTERVAL", 0),
		LeaseDuration:     envDuration("SINUELO_LEASE_DURATION", lease),
		HeartbeatInterval: envDuration("SINUELO_HEARTBEAT_INTERVAL", 0),
		ShutdownGrace:     envDuration("SINUELO_SHUTDOWN_GRACE", 0),
		NoStreaming:       strings.EqualFold(os.Getenv("SINUELO_STREAMING"), "off"),
	}.WithDefaults()
}

func serve(ctx context.Context, logger *slog.Logger, st *store.Store, addr string, tel *telemetry, devKey string) error {
	mux := http.NewServeMux()
	apiSrv := &api.Server{Store: st, Logger: logger, TaskLease: envDuration("SINUELO_TASK_LEASE", 0), Stopping: ctx.Done()}
	mux.Handle("/", apiSrv.Handler())
	if uiEnabled() {
		mux.Handle("GET /ui/", webui.Handler(devKey))
		mux.Handle("GET /{$}", http.RedirectHandler("/ui/", http.StatusFound))
	}
	tel.route = func(r *http.Request) string {
		if r.URL.Path == "/metrics" {
			return "GET /metrics"
		}
		if strings.HasPrefix(r.URL.Path, "/ui/") || r.URL.Path == "/" {
			return "GET /ui/"
		}
		return apiSrv.Route(r)
	}
	if h := tel.apiMetrics(); h != nil {
		mux.Handle("GET /metrics", h)
	}
	srv := &http.Server{Addr: addr, Handler: tel.wrap(mux), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	logger.Info("API listening", "addr", addr)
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
	return nil
}

func banner(u *ui, mode, db, addr string, w worker.Config, dev *devCreds, tel *telemetry) {
	row := func(k, v string) { u.printf("  %s %s\n", u.dim(padRight(k, 10)), v) }
	u.printf("\n%s %s\n\n", u.bold("sinuelo "+mode), u.dim(version))
	if mode != "worker" {
		row("API", u.cyan(httpURL(addr)))
		if uiEnabled() {
			row("UI", u.cyan(httpURL(addr)+"/ui/"))
		}
	}
	cur, _, _, _ := store.MigrationStatus(db)
	row("Postgres", fmt.Sprintf("%s %s", redactURL(db), u.dim(fmt.Sprintf("· schema v%d", cur))))
	if mode != "server" {
		row("Worker", fmt.Sprintf("%s %s", w.ID, u.dim(fmt.Sprintf("· %d slots · lease %s", w.Concurrency, w.LeaseDuration))))
		var models []string
		for _, p := range []struct{ name, env string }{{"anthropic", "ANTHROPIC_API_KEY"}, {"openai", "OPENAI_API_KEY"}} {
			if os.Getenv(p.env) != "" {
				models = append(models, u.green("✓ ")+p.name)
			} else {
				models = append(models, u.dim("– "+p.name+" (no "+p.env+")"))
			}
		}
		models = append(models, u.green("✓ ")+"fake")
		row("Models", strings.Join(models, "   "))
	}
	switch {
	case tel.metricsAddr != "":
		row("Metrics", httpURL(tel.metricsAddr)+"/metrics")
	case tel.metrics != nil && mode != "worker":
		row("Metrics", httpURL(addr)+"/metrics")
	}
	if tel.tracing != "" {
		row("Traces", tel.tracing)
	}
	if dev != nil {
		row("API key", fmt.Sprintf("%s %s", dev.APIKey, u.dim("· saved to "+devFile)))
		u.printf("\n  %s\n", u.dim("Try: sinuelo runs list · sinuelo runs tail <id> · sinuelo doctor"))
	}
	u.printf("\n")
}

// ensureDevCreds reuses the saved dev key if it still works, else creates one.
func ensureDevCreds(ctx context.Context, st *store.Store, addr string) (devCreds, error) {
	if c, _, ok := findDevCreds(); ok {
		if tid, err := st.Authenticate(ctx, c.APIKey); err == nil {
			c.URL, c.TenantID = httpURL(addr), tid.String()
			_, err := writeDevCreds(c)
			return c, err
		}
	}
	var t store.Tenant
	var err error
	if row := st.Pool.QueryRow(ctx, `SELECT id, name, created_at FROM tenants WHERE name = 'dev' ORDER BY created_at LIMIT 1`); row.Scan(&t.ID, &t.Name, &t.CreatedAt) != nil {
		if t, err = st.CreateTenant(ctx, "dev"); err != nil {
			return devCreds{}, err
		}
	}
	key, err := st.CreateAPIKey(ctx, t.ID)
	if err != nil {
		return devCreds{}, err
	}
	c := devCreds{URL: httpURL(addr), APIKey: key, TenantID: t.ID.String()}
	_, err = writeDevCreds(c)
	return c, err
}

func tenantCmd(args []string) error {
	u := newUI()
	if len(args) == 0 || args[0] != "create" {
		return userError{msg: "usage: sinuelo tenant create --name NAME"}
	}
	fs := flags(u, "tenant")
	name := fs.String("name", "", "tenant name (required)")
	jsonOut := fs.Bool("json", false, "print JSON")
	if _, err := flagsParse(fs, args[1:]); err != nil {
		return err
	}
	if *name == "" {
		return userError{msg: "--name is required", hints: []string{"sinuelo tenant create --name acme"}}
	}
	ctx := context.Background()
	if err := store.Migrate(dbURL()); err != nil {
		return dbError(err)
	}
	st, err := store.Open(ctx, dbURL())
	if err != nil {
		return dbError(err)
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
	if *jsonOut {
		u.printf(`{"tenant_id":%q,"name":%q,"api_key":%q}`+"\n", t.ID, t.Name, key)
		return nil
	}
	// Plain "key: value" lines: stable for scripts (the chaos harness parses them).
	u.printf("tenant_id: %s\napi_key:   %s\n", t.ID, key)
	fmt.Fprintln(os.Stderr, u.dim("(store the key now; it is not shown again)"))
	return nil
}

// ---- errors people can act on ----

// dbError explains a database failure and what to do about it.
func dbError(err error) error {
	where := redactURL(dbURL())
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr) && pgErr.Code == "28P01":
		return userError{msg: "Postgres rejected the user/password in " + where,
			hints: []string{"check SINUELO_DATABASE_URL"}}
	case errors.As(err, &pgErr) && pgErr.Code == "3D000":
		return userError{msg: "the database in " + where + " does not exist",
			hints: []string{"create it, or point SINUELO_DATABASE_URL to an existing one"}}
	case store.Unavailable(err) || strings.Contains(err.Error(), "connect"):
		hints := []string{"is Postgres running? with the bundled compose file: docker compose up -d"}
		if os.Getenv("SINUELO_DATABASE_URL") == "" {
			hints = append(hints, "using the default URL; set SINUELO_DATABASE_URL to use another database")
		}
		hints = append(hints, "`sinuelo doctor` checks the whole setup")
		return userError{msg: "can't connect to Postgres at " + where, hints: hints}
	}
	return fmt.Errorf("database: %w", err)
}

func portFree(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return userError{msg: "can't listen on " + addr + ": the port is in use",
			hints: []string{"another `sinuelo dev`/`server` may be running", "or pick another address: SINUELO_HTTP_ADDR=:8091"}}
	}
	return ln.Close()
}

func httpURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// redactURL shows a database URL without its password or query.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(invalid database URL)"
	}
	s := u.Host + u.Path
	if u.User != nil {
		s = u.User.Username() + "@" + s
	}
	return s
}

func envDuration(key string, def time.Duration) time.Duration {
	d, err := time.ParseDuration(os.Getenv(key))
	if err != nil {
		return def
	}
	return d
}

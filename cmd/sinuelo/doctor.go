package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/logx"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

func init() {
	register(&command{name: "doctor", group: "Run Sinuelo", summary: "check database, schema, API, workers and model keys",
		help: `Checks the local setup and explains how to fix what is wrong. Exits with 1
when something is broken, so it also works in scripts and CI.`,
		run: doctor})
}

func doctor(args []string) error {
	u := newUI()
	if _, err := flagsParse(flags(u, "doctor"), args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	failed, warns := false, 0
	warn := func(label, detail string, hints ...string) {
		warns++
		u.check("warn", label, detail)
		for _, h := range hints {
			u.hint(h)
		}
	}
	fail := func(label, detail string, hints ...string) {
		failed = true
		u.check("fail", label, detail)
		for _, h := range hints {
			u.hint(h)
		}
	}
	u.printf("\n%s\n\n", u.bold("sinuelo doctor"))

	// Database.
	db := dbURL()
	st, err := store.Open(ctx, db)
	if err != nil {
		ue, _ := dbError(err).(userError)
		var hints []string
		for _, h := range ue.hints {
			if !strings.Contains(h, "sinuelo doctor") {
				hints = append(hints, h)
			}
		}
		fail("Postgres", u.red(ue.msg), hints...)
		u.printf("\n")
		return userError{msg: "setup has problems; see above"}
	}
	defer st.Close()
	var pgVersion string
	_ = st.Pool.QueryRow(ctx, `SHOW server_version`).Scan(&pgVersion)
	u.check("ok", "Postgres", fmt.Sprintf("%s %s", redactURL(db), u.dim("· PostgreSQL "+strings.Fields(pgVersion + " ")[0])))

	cur, latest, dirty, err := store.MigrationStatus(db)
	switch {
	case err != nil:
		fail("Schema", err.Error())
	case dirty:
		fail("Schema", fmt.Sprintf("migration %d failed halfway (dirty)", cur), "inspect the database, then fix the schema_migrations row")
	case cur < latest:
		warn("Schema", fmt.Sprintf("v%d, this binary ships v%d", cur, latest), "run `sinuelo migrate` (dev and server also migrate on start)")
	case cur > latest:
		warn("Schema", fmt.Sprintf("v%d is newer than this binary (v%d); upgrade sinuelo", cur, latest))
	default:
		u.check("ok", "Schema", fmt.Sprintf("v%d, up to date", cur))
	}

	// API and key.
	dev, devPath, haveDev := findDevCreds()
	apiURL := env("SINUELO_URL", "")
	if apiURL == "" && haveDev {
		apiURL = dev.URL
	}
	if apiURL == "" {
		apiURL = "http://localhost:8090"
	}
	hc := &http.Client{Timeout: 2 * time.Second}
	if res, err := hc.Get(strings.TrimRight(apiURL, "/") + "/health"); err == nil && res.StatusCode == 200 {
		res.Body.Close()
		u.check("ok", "API", apiURL)
	} else {
		warn("API", "not reachable at "+apiURL, "start it with `sinuelo dev` (or `sinuelo server`)")
	}
	key, source := os.Getenv("SINUELO_API_KEY"), "SINUELO_API_KEY"
	if key == "" && haveDev {
		key, source = dev.APIKey, devPath
	}
	if key == "" {
		warn("API key", "none configured for the CLI and SDK", "`sinuelo dev` creates one in "+devFile+"; or set SINUELO_API_KEY")
	} else if _, err := st.Authenticate(ctx, key); err != nil {
		fail("API key", "the key from "+source+" is not valid in this database",
			"if the database was reset, restart `sinuelo dev` to get a new one")
	} else {
		u.check("ok", "API key", mask(key)+u.dim(" · from "+source))
	}

	// Workers.
	workers, err := st.ListWorkers(ctx)
	if err == nil {
		active, slots := 0, 0
		for _, w := range workers {
			if w.Status == "ACTIVE" {
				active++
				slots += w.Concurrency
			}
		}
		if active == 0 {
			warn("Workers", "none running: new runs will wait in PENDING", "`sinuelo dev` includes one; or start `sinuelo worker`")
		} else {
			u.check("ok", "Workers", fmt.Sprintf("%d active, %d slots", active, slots))
		}
	}

	// Work that needs a person.
	q, _ := st.QueueStats(ctx)
	approvals, unknown := q.Approvals, q.Unknown
	queue := fmt.Sprintf("%d ready", q.Ready)
	if q.Ready > 0 && q.OldestReady > time.Minute {
		queue += fmt.Sprintf(" (oldest waiting %s)", logx.HumanDuration(q.OldestReady))
	}
	if approvals+unknown == 0 {
		u.check("ok", "Queue", queue+", nothing waiting on people"+u.dim(" · all tenants"))
	} else {
		var hints []string
		if approvals > 0 {
			hints = append(hints, "sinuelo approvals list")
		}
		if unknown > 0 {
			hints = append(hints, "sinuelo runs list --status suspended")
		}
		warn("Queue", fmt.Sprintf("%s, %d approvals, %d steps to reconcile", queue, approvals, unknown)+u.dim(" · all tenants"), hints...)
	}

	// Model keys, as this shell sees them (workers read their own environment).
	for _, p := range []struct{ name, env string }{{"Anthropic", "ANTHROPIC_API_KEY"}, {"OpenAI", "OPENAI_API_KEY"}} {
		if v := os.Getenv(p.env); v != "" {
			u.check("ok", p.name, mask(v)+u.dim(" · "+p.env))
		} else {
			u.check("info", p.name, u.dim(p.env+" not set in this shell (needed by workers that run "+strings.ToLower(p.name)+" models)"))
		}
	}
	u.printf("\n")
	if failed {
		return userError{msg: "setup has problems; see above"}
	}
	if warns > 0 {
		u.printf("%s\n", u.yel(fmt.Sprintf("Working, with %s to look at.", plural(warns, "warning"))))
		return nil
	}
	u.printf("%s\n", u.green("All good."))
	return nil
}

// mask shows the start and end of a secret: "sk_3f2a…9c1e".
func mask(s string) string {
	if len(s) <= 12 {
		return strings.Repeat("•", len(s))
	}
	return s[:6] + "…" + s[len(s)-4:]
}

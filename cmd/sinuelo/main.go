// Command sinuelo is the single binary: it runs the runtime (server, worker,
// dev) and is the operator's tool (runs, approvals, reconcile, doctor).
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
)

type command struct {
	name, group, args, summary, help string
	run                              func(args []string) error
}

var commands []*command

func register(c *command) { commands = append(commands, c) }

func find(name string) *command {
	for _, c := range commands {
		if c.name == name {
			return c
		}
	}
	return nil
}

var groups = []string{"Run Sinuelo", "Operate", "Admin"}

// order is how commands are listed in help, most used first.
var order = []string{"dev", "server", "worker", "doctor", "runs", "approvals", "reconcile", "agents", "workers", "migrate", "tenant", "key"}

func usage(u *ui) {
	u.printf("%s %s\n\n", u.bold("sinuelo"), u.dim("— durable runtime for AI agents · "+version))
	u.printf("%s sinuelo <command> [flags]\n", u.dim("usage:"))
	for _, g := range groups {
		u.printf("\n%s\n", u.bold(g))
		for _, name := range order {
			if c := find(name); c != nil && c.group == g {
				u.printf("  %s %s\n", padRight(c.name, 11), c.summary)
			}
		}
	}
	u.printf("\n%s\n", u.dim("Run `sinuelo help <command>` for details, `sinuelo help env` for environment variables."))
	u.printf("%s\n", u.dim("Getting started: `docker compose up -d`, then `sinuelo dev`."))
}

const envHelp = `Environment variables

Runtime (dev, server, worker)
  SINUELO_DATABASE_URL        Postgres URL
  SINUELO_DB_MAX_CONNS        Postgres connections per process (default max(4, CPUs));
                              keep processes × this under Postgres max_connections
                              default postgres://sinuelo:sinuelo@localhost:55432/sinuelo?sslmode=disable
  SINUELO_STATE_CACHE_MB      memory for the run states a process keeps (default 64;
                              0 keeps none)
  SINUELO_HTTP_ADDR           API listen address (default :8090)
  SINUELO_LOG_FORMAT          auto | pretty | json  (auto: pretty on a terminal, json otherwise)
  SINUELO_LOG_LEVEL           debug | info | warn | error (default info)
  NO_COLOR                    disable colors
  SINUELO_METRICS             off disables /metrics (default on)
  SINUELO_METRICS_ADDR        serve /metrics only on this address, not on the API port
                              (workers without an API need it to be scraped)
  SINUELO_METRICS_TOKEN       require "Authorization: Bearer <token>" on /metrics
                              (default: none, anyone who reaches the port can read it)
  OTEL_EXPORTER_OTLP_ENDPOINT send traces over OTLP/HTTP (e.g. http://localhost:4318)

Worker
  ANTHROPIC_API_KEY, ANTHROPIC_BASE_URL   Anthropic models ("anthropic:claude-opus-5-5")
  OPENAI_API_KEY, OPENAI_BASE_URL         OpenAI models ("openai:gpt-4.1")
  SINUELO_WORKER_ID                       default <hostname>-<random>
  SINUELO_WORKER_CONCURRENCY              runs in parallel (default 100)
  SINUELO_STREAMING                       off asks models for whole replies, for servers that cannot
                                          stream or report no token usage when they do (default on)
  SINUELO_LEASE_DURATION                  how long a run stays owned without heartbeats (30s)
  SINUELO_HEARTBEAT_INTERVAL              (10s)
  SINUELO_POLL_INTERVAL                   idle polling, besides LISTEN/NOTIFY (500ms)
  SINUELO_SHUTDOWN_GRACE                  time to finish steps on Ctrl+C before handing runs back (20s)
  SINUELO_TASK_LEASE                      tool worker lease between heartbeats (30s)

HTTP tools (dev, worker)
  SINUELO_TOOL_ENV            variables that "env:NAME" tool headers may read, each bound to
                              the hosts it may be sent to: NAME=host or NAME=host:port,
                              comma-separated; repeat NAME for more hosts. No wildcards.
                              Every tenant's agents may use a listed variable with its hosts.
                              default: empty, no variable can be read
                              e.g. CRM_TOKEN=crm.internal,STRIPE_KEY=api.stripe.com:443
  SINUELO_TOOL_ALLOWED_HOSTS  the only hosts HTTP tools may call: host or host:port,
                              comma-separated (default: any). Set it if tenants are untrusted:
                              private networks and localhost are otherwise reachable.
  Link-local and cloud metadata addresses are always refused, and redirects are not
  followed. With HTTP_PROXY/HTTPS_PROXY set, the proxy resolves names itself, so it
  must enforce the address rules too.

Operator commands (runs, approvals, reconcile, agents, workers)
  SINUELO_URL                 API address (default from .sinuelo/dev.json, else http://localhost:8090)
  SINUELO_API_KEY             API key (default from .sinuelo/dev.json, written by ` + "`sinuelo dev`" + `)
`

func main() {
	u := newUI()
	args := os.Args[1:]
	if len(args) == 0 {
		usage(u)
		return
	}
	switch args[0] {
	case "-h", "--help", "help":
		if len(args) > 1 {
			if args[1] == "env" {
				u.printf("%s", envHelp)
				return
			}
			if c := find(args[1]); c != nil {
				commandHelp(u, c)
				return
			}
		}
		usage(u)
		return
	case "-v", "--version", "version":
		u.printf("sinuelo %s\n", version)
		return
	}
	c := find(args[0])
	if c == nil {
		fmt.Fprintf(os.Stderr, "%s unknown command %q\n", u.red("error:"), args[0])
		if s := suggest(args[0]); s != "" {
			fmt.Fprintf(os.Stderr, "  did you mean %s?\n", u.bold(s))
		}
		fmt.Fprintln(os.Stderr, u.dim("  run `sinuelo help` for the list of commands"))
		os.Exit(2)
	}
	if err := c.run(args[1:]); err != nil {
		os.Exit(report(u, err))
	}
}

func commandHelp(u *ui, c *command) {
	u.printf("%s %s\n\n%s\n", u.bold("sinuelo "+c.name), c.args, c.summary)
	if c.help != "" {
		u.printf("\n%s\n", strings.TrimRight(c.help, "\n"))
	}
}

// report prints err for a person and returns the exit code.
func report(u *ui, err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	var ue userError
	if errors.As(err, &ue) {
		fmt.Fprintf(os.Stderr, "%s %s\n", u.red("error:"), ue.msg)
		for _, h := range ue.hints {
			fmt.Fprintf(os.Stderr, "  %s %s\n", u.dim("→"), h)
		}
		return 1
	}
	var ae *apiError
	if errors.As(err, &ae) {
		fmt.Fprintf(os.Stderr, "%s %s %s\n", u.red("error:"), ae.Message, u.dim(fmt.Sprintf("(%d %s)", ae.Status, ae.Code)))
		return 1
	}
	fmt.Fprintf(os.Stderr, "%s %v\n", u.red("error:"), err)
	return 1
}

// suggest finds the closest command name, for typos.
func suggest(s string) string {
	best, bestD := "", 3
	names := make([]string, 0, len(commands))
	for _, c := range commands {
		names = append(names, c.name)
	}
	sort.Strings(names)
	for _, n := range names {
		if d := levenshtein(s, n); d < bestD {
			best, bestD = n, d
		}
	}
	return best
}

func levenshtein(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// flags builds a FlagSet whose -h prints the command's help.
func flags(u *ui, c string) *flag.FlagSet {
	fs := flag.NewFlagSet(c, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		if cmd := find(c); cmd != nil {
			commandHelp(u, cmd)
		}
		u.printf("\n%s\n", u.bold("Flags"))
		fs.SetOutput(u.out)
		fs.PrintDefaults()
	}
	return fs
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// flagsParse parses flags that may come before or after positional
// arguments ("runs show abc --json" and "runs show --json abc").
func flagsParse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

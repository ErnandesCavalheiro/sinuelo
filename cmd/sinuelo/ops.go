package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/user"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/logx"
	"github.com/ErnandesCavalheiro/sinuelo/internal/observe"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

func init() {
	register(&command{name: "runs", group: "Operate", args: "list | show <id> | tail [id] | cancel <id> | resume <id>",
		summary: "inspect and control runs",
		help: `Subcommands
  list                 recent runs           --status S  --agent NAME  --limit N  --json
  show <id>            one run: steps, cost, what it is waiting for   --json
  tail [id]            follow a run live (default: the most recent)   --verbose
  cancel <id>          cancel a run          --reason TEXT
  resume <id>          continue a run paused by a limit or by worker errors
                       --max-steps N  --max-cost USD  --max-duration 10m

<id> is the full run id or its last digits, as shown in logs (e.g. 3fd2a91c).`,
		run: runsCmd})
	register(&command{name: "approvals", group: "Operate", args: "list | approve <id> | reject <id>",
		summary: "list and decide tool calls waiting for a human",
		help: `Subcommands
  list                 pending approvals     --all  --run ID  --json
  approve <id>         let the tool call run         --comment TEXT  --by NAME
                       <id> is the approval's or its run's
  reject <id>          refuse it; the model is told  --comment TEXT  --by NAME`,
		run: approvalsCmd})
	register(&command{name: "reconcile", group: "Operate", args: "<run> <step> completed|failed|retry",
		summary: "resolve a step whose outcome is unknown",
		help: `When a non-idempotent tool call may or may not have happened (timeout, crash),
Sinuelo does not repeat it: the step becomes UNKNOWN and the run waits for you.
Check the outside system, then tell Sinuelo what happened:

  completed   it happened       --output JSON  (the result the model will see)
  failed      it did not, and should not be retried   --message TEXT
  retry       it did not; run it again

<step> is the step key (tool:3:toolu_…) or its number in ` + "`sinuelo runs show`" + `.`,
		run: reconcileCmd})
	register(&command{name: "agents", group: "Operate", args: "list", summary: "list registered agents", run: agentsCmd})
	register(&command{name: "workers", group: "Operate", args: "list", summary: "list workers and their health", run: workersCmd})
}

// common flags of operator commands
type opFlags struct {
	url, key string
	json     bool
}

func addOpFlags(u *ui, name string) (*opFlags, *flag.FlagSet, func(args []string) ([]string, *client, error)) {
	fs := flags(u, name)
	o := &opFlags{}
	fs.StringVar(&o.url, "url", "", "API address (default SINUELO_URL or .sinuelo/dev.json)")
	fs.StringVar(&o.key, "api-key", "", "API key (default SINUELO_API_KEY or .sinuelo/dev.json)")
	fs.BoolVar(&o.json, "json", false, "print JSON")
	return o, fs, func(args []string) ([]string, *client, error) {
		pos, err := flagsParse(fs, args)
		if err != nil {
			return nil, nil, err
		}
		c, err := newClient(o.url, o.key)
		return pos, c, err
	}
}

func printJSON(u *ui, v any) error {
	b, _ := json.MarshalIndent(v, "", "  ")
	u.printf("%s\n", b)
	return nil
}

// ---- runs ----

func runsCmd(args []string) error {
	u := newUI()
	if len(args) == 0 {
		commandHelp(u, find("runs"))
		return nil
	}
	sub, args := args[0], args[1:]
	o, fs, parse := addOpFlags(u, "runs")
	ctx := context.Background()
	switch sub {
	case "list", "ls":
		status := fs.String("status", "", "filter by status (pending, running, waiting, suspended, completed, failed, cancelled)")
		agentName := fs.String("agent", "", "filter by agent name")
		limit := fs.Int("limit", 20, "how many")
		_, c, err := parse(args)
		if err != nil {
			return err
		}
		q := fmt.Sprintf("/v1/runs?limit=%d", min(max(*limit, 1), 200))
		if *status != "" {
			q += "&status=" + strings.ToUpper(*status)
		}
		var resp struct{ Data []store.Run }
		if err := c.do(ctx, "GET", q, nil, &resp); err != nil {
			return err
		}
		runs := resp.Data
		if *agentName != "" {
			kept := runs[:0]
			for _, r := range runs {
				if r.AgentName == *agentName {
					kept = append(kept, r)
				}
			}
			runs = kept
		}
		if o.json {
			return printJSON(u, runs)
		}
		if len(runs) == 0 {
			u.printf("%s\n", u.dim("no runs yet. Start one from the SDK or with POST /v1/runs."))
			return nil
		}
		t := u.table("id", "agent", "status", "steps", "cost", "created", "")
		for _, r := range runs {
			note := ""
			if r.SuspendReason != nil && r.Status == "SUSPENDED" {
				note = u.dim(humanReason(*r.SuspendReason))
			}
			t.row(logx.ShortID(r.ID.String()), fmt.Sprintf("%s v%d", r.AgentName, r.AgentVersion), u.status(string(r.Status)),
				r.StepsCompleted, money(r.CostUSD), u.dim(ago(r.CreatedAt)), note)
		}
		t.flush()
		return nil

	case "show":
		pos, c, err := parse(args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return userError{msg: "usage: sinuelo runs show <id>"}
		}
		run, err := resolveRun(ctx, c, pos[0])
		if err != nil {
			return err
		}
		return showRun(ctx, u, c, run, o.json)

	case "tail", "follow":
		verbose := fs.Bool("verbose", false, "also show step scheduling details")
		pos, c, err := parse(args)
		if err != nil {
			return err
		}
		var run store.Run
		if len(pos) == 0 {
			var resp struct{ Data []store.Run }
			if err := c.do(ctx, "GET", "/v1/runs?limit=1", nil, &resp); err != nil {
				return err
			}
			if len(resp.Data) == 0 {
				return userError{msg: "there are no runs to follow yet"}
			}
			run = resp.Data[0]
		} else if run, err = resolveRun(ctx, c, pos[0]); err != nil {
			return err
		}
		return tailRun(u, c, run, *verbose)

	case "cancel":
		reason := fs.String("reason", "", "why (kept in the journal)")
		pos, c, err := parse(args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return userError{msg: "usage: sinuelo runs cancel <id>"}
		}
		run, err := resolveRun(ctx, c, pos[0])
		if err != nil {
			return err
		}
		var out store.Run
		if err := c.do(ctx, "POST", "/v1/runs/"+run.ID.String()+"/cancel", map[string]string{"reason": *reason}, &out); err != nil {
			return err
		}
		if o.json {
			return printJSON(u, out)
		}
		if out.Status == "CANCELLED" {
			u.printf("%s run %s cancelled\n", u.green("✓"), logx.ShortID(out.ID.String()))
		} else {
			u.printf("%s cancel requested for %s; it stops after its current step\n", u.green("✓"), logx.ShortID(out.ID.String()))
		}
		return nil

	case "resume":
		steps := fs.Int("max-steps", 0, "new step limit")
		cost := fs.Float64("max-cost", 0, "new cost limit in USD")
		dur := fs.Duration("max-duration", 0, "new duration limit, e.g. 30m")
		pos, c, err := parse(args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return userError{msg: "usage: sinuelo runs resume <id> [--max-steps N]"}
		}
		run, err := resolveRun(ctx, c, pos[0])
		if err != nil {
			return err
		}
		limits := map[string]any{}
		if *steps > 0 {
			limits["max_steps"] = *steps
		}
		if *cost > 0 {
			limits["max_cost"] = *cost
		}
		if *dur > 0 {
			limits["max_duration_seconds"] = int(dur.Seconds())
		}
		var body any
		if len(limits) > 0 {
			body = map[string]any{"limits": limits}
		}
		var out store.Run
		if err := c.do(ctx, "POST", "/v1/runs/"+run.ID.String()+"/resume", body, &out); err != nil {
			return explainConflict(err, run)
		}
		if o.json {
			return printJSON(u, out)
		}
		u.printf("%s run %s resumed\n", u.green("✓"), logx.ShortID(out.ID.String()))
		return nil
	}
	return userError{msg: "unknown subcommand " + strconv.Quote(sub), hints: []string{"sinuelo help runs"}}
}

// resolveRun accepts a full id or the last digits shown in logs.
func resolveRun(ctx context.Context, c *client, id string) (store.Run, error) {
	var run store.Run
	if full, err := uuid.Parse(id); err == nil {
		return run, c.do(ctx, "GET", "/v1/runs/"+full.String(), nil, &run)
	}
	frag := strings.ToLower(strings.ReplaceAll(id, "-", ""))
	if !isHexString(frag) {
		return run, userError{msg: strconv.Quote(id) + " is not a run id", hints: []string{"run ids are hex, like 3fd2a91c; see them with: sinuelo runs list"}}
	}
	if len(frag) < 4 {
		return run, userError{msg: "run id too short: give at least 4 characters"}
	}
	var resp struct{ Data []store.Run }
	if err := c.do(ctx, "GET", "/v1/runs?limit=5&id="+frag, nil, &resp); err != nil {
		return run, err
	}
	switch len(resp.Data) {
	case 0:
		return run, userError{msg: "no run matches " + id, hints: []string{"sinuelo runs list"}}
	case 1:
		return resp.Data[0], nil
	}
	return run, userError{msg: fmt.Sprintf("%q matches more than one run; give more digits", id),
		hints: []string{"the short id in logs and `sinuelo runs list` is enough, e.g. " + logx.ShortID(resp.Data[0].ID.String())}}
}

func showRun(ctx context.Context, u *ui, c *client, run store.Run, asJSON bool) error {
	id := run.ID.String()
	var steps struct{ Data []store.Step }
	var evs struct{ Data []events.Event }
	var aps struct{ Data []store.Approval }
	for _, call := range []struct {
		path string
		out  any
	}{{"/v1/runs/" + id + "/steps", &steps}, {"/v1/runs/" + id + "/events?limit=1000", &evs}, {"/v1/approvals?run_id=" + id, &aps}} {
		if err := c.do(ctx, "GET", call.path, nil, call.out); err != nil {
			return err
		}
	}
	if asJSON {
		return printJSON(u, map[string]any{"run": run, "steps": steps.Data, "approvals": aps.Data})
	}
	usage := map[string]*events.Usage{}
	for _, e := range evs.Data {
		if e.Type == events.StepCompleted {
			if p, err := events.Decode[events.StepCompletedPayload](e); err == nil && p.Usage != nil {
				usage[p.StepKey] = p.Usage
			}
		}
	}

	short := logx.ShortID(id)
	u.printf("\n%s %s  %s v%d  %s\n", u.bold("Run"), u.bold(short), run.AgentName, run.AgentVersion, u.status(string(run.Status)))
	facts := []string{"created " + ago(run.CreatedAt)}
	if run.StartedAt != nil && run.CompletedAt != nil {
		facts = append(facts, "took "+logx.HumanDuration(run.CompletedAt.Sub(*run.StartedAt)))
	}
	facts = append(facts, plural(run.StepsCompleted, "step"), money(run.CostUSD))
	u.printf("  %s\n", u.dim(strings.Join(facts, " · ")))
	u.printf("  %s %s\n", u.dim("id     "), id)
	u.printf("  %s %s\n", u.dim("input  "), truncate(textOf(run.Input), 100))
	if len(run.Output) > 0 && string(run.Output) != "null" {
		u.printf("  %s %s\n", u.dim("output "), truncate(textOf(run.Output), 100))
	}
	if len(run.Error) > 0 && string(run.Error) != "null" {
		var e events.ErrorInfo
		_ = json.Unmarshal(run.Error, &e)
		u.printf("  %s %s\n", u.dim("error  "), u.red(e.Code+": "+truncate(e.Message, 120)))
	}

	if len(steps.Data) > 0 {
		u.printf("\n%s\n", u.bold("Steps"))
		t := u.table("#", "step", "status", "try", "took", "detail")
		for _, s := range steps.Data {
			name := s.Name
			if s.Type == "LLM_CALL" || name == "" {
				name = "model"
			}
			took := ""
			if s.StartedAt != nil && s.CompletedAt != nil {
				took = logx.HumanDuration(s.CompletedAt.Sub(*s.StartedAt))
			}
			detail := ""
			if us := usage[s.Key]; us != nil {
				detail = fmt.Sprintf("%d→%d tok · %s", us.InputTokens, us.OutputTokens, money(us.CostUSD))
			} else if len(s.Error) > 0 && string(s.Error) != "null" {
				var e events.ErrorInfo
				_ = json.Unmarshal(s.Error, &e)
				detail = u.yel(truncate(e.Message, 60))
			}
			t.row(s.Sequence, name, u.status(string(s.Status)), s.Attempt, took, u.dim(detail))
		}
		t.flush()
	}

	// What it is waiting for, and the exact command to move it on.
	var todo []string
	for _, a := range aps.Data {
		if a.Status == "PENDING" {
			todo = append(todo, fmt.Sprintf("%s %s wants to run %s %s\n      sinuelo approvals approve %s   %s",
				u.c(cMag, "⏸"), "approval:", u.bold(a.Tool), u.dim(truncate(string(a.Input), 60)),
				logx.ShortID(a.ID.String()), u.dim("(or reject)")))
		}
	}
	for _, s := range steps.Data {
		if s.Status == "UNKNOWN" {
			todo = append(todo, fmt.Sprintf("%s step %d (%s) may or may not have happened. Check the outside system, then:\n      sinuelo reconcile %s %d completed --output '{...}'   %s",
				u.red("⚠"), s.Sequence, s.Name, short, s.Sequence, u.dim("(or failed / retry)")))
		}
	}
	if run.Status == "SUSPENDED" && run.SuspendReason != nil && strings.HasPrefix(*run.SuspendReason, "limit_exceeded:") {
		limit := strings.TrimPrefix(*run.SuspendReason, "limit_exceeded:")
		todo = append(todo, fmt.Sprintf("%s paused: %s reached\n      sinuelo runs resume %s --%s N",
			u.c(cMag, "⏸"), limit, short, strings.ReplaceAll(limit, "_", "-")))
	}
	if run.Status == "SUSPENDED" && run.SuspendReason != nil && *run.SuspendReason == events.WorkerError {
		msg := "see the worker's log"
		for _, e := range evs.Data { // the last one is why it is suspended now
			if p, err := events.Decode[events.ReasonPayload](e); e.Type == events.RunSuspended && err == nil && p.Error != nil {
				msg = p.Error.Message
			}
		}
		todo = append(todo, fmt.Sprintf("%s workers keep failing to run it: %s\n      once fixed: sinuelo runs resume %s",
			u.red("⚠"), truncate(msg, 200), short))
	}
	if len(todo) > 0 {
		u.printf("\n%s\n", u.bold("Waiting on you"))
		for _, t := range todo {
			u.printf("  %s\n", t)
		}
	}
	u.printf("\n")
	return nil
}

// tailRun follows the run's journal over SSE and renders it like the worker output.
func tailRun(u *ui, c *client, run store.Run, verbose bool) error {
	opts := logx.FromEnv()
	if verbose {
		opts.Level = "debug"
	}
	obs := &observe.Observer{Log: logx.New(os.Stdout, opts)}
	obs.SetAgentName(run.AgentID, run.AgentName)
	state := events.NewRunState(run.ID)
	var tenant uuid.UUID
	last := int64(0)
	fmt.Fprintf(os.Stderr, "%s\n", u.dim(fmt.Sprintf("following run %s (%s v%d) · Ctrl+C to stop", logx.ShortID(run.ID.String()), run.AgentName, run.AgentVersion)))
	for attempt := 0; ; attempt++ {
		req, _ := http.NewRequest("GET", c.base+"/v1/runs/"+run.ID.String()+"/events", nil)
		req.Header.Set("Authorization", "Bearer "+c.key)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Last-Event-ID", strconv.FormatInt(last, 10))
		res, err := (&http.Client{}).Do(req)
		if err != nil {
			if attempt > 30 {
				return c.connError(err)
			}
			time.Sleep(time.Second) // server restarting: pick up where we left off
			continue
		}
		if res.StatusCode != 200 {
			res.Body.Close()
			return &apiError{Status: res.StatusCode, Code: "stream", Message: "could not follow the run"}
		}
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 1<<20), 8<<20)
		for sc.Scan() {
			line := sc.Text()
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var e events.Event
			if json.Unmarshal([]byte(data), &e) != nil || e.Sequence <= last {
				continue
			}
			if err := state.Apply(e); err != nil {
				continue
			}
			last = e.Sequence
			if state.AgentVersion == 0 {
				state.AgentVersion = run.AgentVersion
			}
			obs.Observe(store.Appended{TenantID: tenant, State: state, Events: []events.Event{e}})
		}
		res.Body.Close()
		if state.Status.Terminal() {
			return nil
		}
		attempt = 0
		time.Sleep(500 * time.Millisecond)
	}
}

// ---- approvals ----

func approvalsCmd(args []string) error {
	u := newUI()
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"list"}, args...) // `sinuelo approvals --json` lists
	}
	sub, args := args[0], args[1:]
	o, fs, parse := addOpFlags(u, "approvals")
	ctx := context.Background()
	switch sub {
	case "list", "ls":
		all := fs.Bool("all", false, "include decided approvals")
		runID := fs.String("run", "", "only this run")
		_, c, err := parse(args)
		if err != nil {
			return err
		}
		q := "/v1/approvals?limit=200"
		if !*all {
			q += "&status=pending"
		}
		if *runID != "" {
			run, err := resolveRun(ctx, c, *runID)
			if err != nil {
				return err
			}
			q += "&run_id=" + run.ID.String()
		}
		var resp struct{ Data []store.Approval }
		if err := c.do(ctx, "GET", q, nil, &resp); err != nil {
			return err
		}
		if o.json {
			return printJSON(u, resp.Data)
		}
		if len(resp.Data) == 0 {
			u.printf("%s\n", u.dim("nothing waiting for approval."))
			return nil
		}
		t := u.table("id", "run", "tool", "input", "status", "requested")
		for _, a := range resp.Data {
			t.row(logx.ShortID(a.ID.String()), logx.ShortID(a.RunID.String()), u.bold(a.Tool), u.dim(truncate(string(a.Input), 50)),
				u.status(a.Status), u.dim(ago(a.CreatedAt)))
		}
		t.flush()
		return nil

	case "approve", "reject":
		comment := fs.String("comment", "", "note kept with the decision (and shown to the model on reject)")
		by := fs.String("by", currentUser(), "who decided")
		pos, c, err := parse(args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return userError{msg: "usage: sinuelo approvals " + sub + " <id>  (an approval id, or the id of its run)", hints: []string{"see ids with: sinuelo approvals list"}}
		}
		var resp struct{ Data []store.Approval }
		if err := c.do(ctx, "GET", "/v1/approvals?status=pending&limit=200", nil, &resp); err != nil {
			return err
		}
		want := strings.ToLower(strings.ReplaceAll(pos[0], "-", ""))
		var match []store.Approval
		for _, a := range resp.Data {
			full := strings.ReplaceAll(a.ID.String(), "-", "")
			if strings.HasPrefix(logx.ShortID(full), want) || strings.HasPrefix(full, want) || strings.HasSuffix(full, want) {
				match = append(match, a)
			}
		}
		if len(match) == 0 {
			// A run id works too: the run's pending approval is the one meant.
			for _, a := range resp.Data {
				full := strings.ReplaceAll(a.RunID.String(), "-", "")
				if strings.HasPrefix(logx.ShortID(full), want) || strings.HasPrefix(full, want) || strings.HasSuffix(full, want) {
					match = append(match, a)
				}
			}
		}
		switch len(match) {
		case 0:
			return userError{msg: "no pending approval matches " + pos[0], hints: []string{"sinuelo approvals list"}}
		case 1:
		default:
			hints := []string{"sinuelo approvals list"}
			for _, a := range match {
				hints = append(hints, fmt.Sprintf("sinuelo approvals %s %s   (%s %s)", sub, logx.ShortID(a.ID.String()), a.Tool, truncate(string(a.Input), 40)))
			}
			return userError{msg: fmt.Sprintf("%q matches %d approvals; name one by its own id", pos[0], len(match)), hints: hints}
		}
		a := match[0]
		var out store.Run
		if err := c.do(ctx, "POST", "/v1/runs/"+a.RunID.String()+"/approvals/"+a.ID.String(),
			map[string]string{"decision": sub, "comment": *comment, "decided_by": *by}, &out); err != nil {
			return err
		}
		if o.json {
			return printJSON(u, out)
		}
		verb := map[string]string{"approve": u.green("✓ approved"), "reject": u.yel("✗ rejected")}[sub]
		others := 0
		for _, o := range resp.Data {
			if o.RunID == a.RunID && o.ID != a.ID {
				others++
			}
		}
		next := "the run continues"
		if others > 0 {
			next = fmt.Sprintf("%s of the run still to decide", plural(others, "approval"))
		}
		u.printf("%s %s for run %s; %s\n", verb, u.bold(a.Tool), logx.ShortID(a.RunID.String()), next)
		return nil
	}
	return userError{msg: "unknown subcommand " + strconv.Quote(sub), hints: []string{"sinuelo help approvals"}}
}

func currentUser() string {
	if u, err := user.Current(); err == nil {
		if i := strings.LastIndex(u.Username, `\`); i >= 0 {
			return u.Username[i+1:]
		}
		return u.Username
	}
	return ""
}

// ---- reconcile ----

func reconcileCmd(args []string) error {
	u := newUI()
	o, fs, parse := addOpFlags(u, "reconcile")
	output := fs.String("output", "", "JSON result of the call (for completed)")
	message := fs.String("message", "", "what happened (for failed)")
	pos, c, err := parse(args)
	if err != nil {
		return err
	}
	if len(pos) != 3 {
		commandHelp(u, find("reconcile"))
		return userError{msg: "expected: sinuelo reconcile <run> <step> completed|failed|retry"}
	}
	outcome := pos[2]
	if outcome != "completed" && outcome != "failed" && outcome != "retry" {
		return userError{msg: "outcome must be completed, failed or retry"}
	}
	ctx := context.Background()
	run, err := resolveRun(ctx, c, pos[0])
	if err != nil {
		return err
	}
	stepKey := pos[1]
	if n, err := strconv.Atoi(stepKey); err == nil {
		var steps struct{ Data []store.Step }
		if err := c.do(ctx, "GET", "/v1/runs/"+run.ID.String()+"/steps", nil, &steps); err != nil {
			return err
		}
		stepKey = ""
		for _, s := range steps.Data {
			if s.Sequence == n {
				stepKey = s.Key
			}
		}
		if stepKey == "" {
			return userError{msg: fmt.Sprintf("run %s has no step %d", logx.ShortID(run.ID.String()), n)}
		}
	}
	body := map[string]any{"outcome": outcome}
	if *output != "" {
		if !json.Valid([]byte(*output)) {
			return userError{msg: "--output must be valid JSON", hints: []string{`e.g. --output '{"refund_id":"re_123"}' or --output '"done"'`}}
		}
		body["output"] = json.RawMessage(*output)
	}
	if *message != "" {
		body["message"] = *message
	}
	var out store.Run
	if err := c.do(ctx, "POST", "/v1/runs/"+run.ID.String()+"/steps/"+stepKey+"/reconcile", body, &out); err != nil {
		return explainConflict(err, run)
	}
	if o.json {
		return printJSON(u, out)
	}
	next := "the run continues"
	if out.Status == "SUSPENDED" && out.SuspendReason != nil {
		next = "the run still waits: " + humanReason(*out.SuspendReason)
	}
	u.printf("%s step marked %s; %s\n", u.green("✓"), outcome, next)
	return nil
}

func explainConflict(err error, run store.Run) error {
	if ae, ok := err.(*apiError); ok && ae.Status == 409 {
		return userError{msg: ae.Message, hints: []string{"see the run's state: sinuelo runs show " + logx.ShortID(run.ID.String())}}
	}
	return err
}

// ---- agents & workers ----

func agentsCmd(args []string) error {
	u := newUI()
	o, _, parse := addOpFlags(u, "agents")
	_, c, err := parse(trimSub(args, "list"))
	if err != nil {
		return err
	}
	var resp struct{ Data []store.Agent }
	if err := c.do(context.Background(), "GET", "/v1/agents?limit=200", nil, &resp); err != nil {
		return err
	}
	if o.json {
		return printJSON(u, resp.Data)
	}
	if len(resp.Data) == 0 {
		u.printf("%s\n", u.dim("no agents yet. Register one with the SDK (sinuelo.serve) or POST /v1/agents."))
		return nil
	}
	t := u.table("name", "version", "model", "tools", "created")
	for _, a := range resp.Data {
		var cfg struct {
			Model string `json:"model"`
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		_ = json.Unmarshal(a.Configuration, &cfg)
		var tools []string
		for _, tl := range cfg.Tools {
			tools = append(tools, tl.Name)
		}
		t.row(u.bold(a.Name), a.Version, cfg.Model, u.dim(truncate(strings.Join(tools, ", "), 50)), u.dim(ago(a.CreatedAt)))
	}
	t.flush()
	return nil
}

func workersCmd(args []string) error {
	u := newUI()
	o, _, parse := addOpFlags(u, "workers")
	_, c, err := parse(trimSub(args, "list"))
	if err != nil {
		return err
	}
	var resp struct{ Data []store.WorkerInfo }
	if err := c.do(context.Background(), "GET", "/v1/workers", nil, &resp); err != nil {
		return err
	}
	if o.json {
		return printJSON(u, resp.Data)
	}
	if len(resp.Data) == 0 {
		u.printf("%s\n", u.dim("no workers have registered. Start one with `sinuelo worker` (or `sinuelo dev`)."))
		return nil
	}
	t := u.table("id", "status", "host", "busy", "heartbeat", "up")
	for _, w := range resp.Data {
		st := w.Status
		switch st {
		case "ACTIVE":
			st = u.green(st)
		case "UNRESPONSIVE":
			st = u.red(st)
		default:
			st = u.dim(st)
		}
		t.row(w.ID, st, w.Hostname, fmt.Sprintf("%d/%d", w.ActiveRuns, w.Concurrency), u.dim(ago(w.LastHeartbeatAt)), u.dim(ago(w.StartedAt)))
	}
	t.flush()
	return nil
}

func trimSub(args []string, sub string) []string {
	if len(args) > 0 && args[0] == sub {
		return args[1:]
	}
	return args
}

// ---- helpers ----

func textOf(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		for _, k := range []string{"message", "text"} {
			if s, ok := m[k].(string); ok {
				return strconv.Quote(s)
			}
		}
	}
	return string(raw)
}

func humanReason(r string) string {
	switch {
	case r == "approval_required":
		return "waiting for approval"
	case r == "reconciliation_required":
		return "needs reconciliation"
	case r == events.WorkerError:
		return "worker errors"
	case strings.HasPrefix(r, "limit_exceeded:"):
		return strings.TrimPrefix(r, "limit_exceeded:") + " reached"
	}
	return r
}

func isHexString(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return s != ""
}

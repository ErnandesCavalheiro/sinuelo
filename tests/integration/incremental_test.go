package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

// exported renders every exported field of a state, raw JSON byte for byte.
func exported(v any) string {
	var b strings.Builder
	var walk func(reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Pointer:
			if v.IsNil() {
				b.WriteString("nil")
				return
			}
			walk(v.Elem())
		case reflect.Struct:
			if s, ok := v.Interface().(fmt.Stringer); ok {
				b.WriteString(s.String())
				return
			}
			b.WriteString("{")
			for i := range v.NumField() {
				if f := v.Type().Field(i); f.IsExported() {
					b.WriteString(f.Name + ":")
					walk(v.Field(i))
					b.WriteString(" ")
				}
			}
			b.WriteString("}")
		case reflect.Slice:
			if v.Type().Elem().Kind() == reflect.Uint8 {
				fmt.Fprintf(&b, "%q", v.Bytes())
				return
			}
			b.WriteString("[")
			for i := range v.Len() {
				walk(v.Index(i))
				b.WriteString(",")
			}
			b.WriteString("]")
		default:
			fmt.Fprintf(&b, "%v", v.Interface())
		}
	}
	walk(reflect.ValueOf(v))
	return b.String()
}

// leased plays the worker that holds a run: it keeps the state and appends
// from it.
type leased struct {
	t     *testing.T
	e     *env
	run   uuid.UUID
	token int64
	state *events.RunState
}

func newLeased(t *testing.T, e *env) *leased {
	t.Helper()
	e.noWorker = true
	run, _ := e.createRun(e.createAgent("incremental-"+uuid.NewString()).ID, "")
	return &leased{t: t, e: e, run: run.ID}
}

func (l *leased) append(evs ...events.Event) {
	l.t.Helper()
	next, err := st.AppendEventsFrom(context.Background(), l.e.tenant, l.run, &l.token, l.state, evs)
	if err != nil {
		l.t.Fatalf("append %s: %v", evs[0].Type, err)
	}
	l.state = next
	l.check()
}

func (l *leased) check() {
	l.t.Helper()
	full, err := st.RebuildState(context.Background(), l.e.tenant, l.run)
	if err != nil {
		l.t.Fatal(err)
	}
	if got, want := exported(l.state), exported(full); got != want {
		l.t.Fatalf("incremental state differs from the journal\n got %s\nwant %s", got, want)
	}
}

func (l *leased) journalLen() int { return len(l.e.journal(l.run)) }

func (l *leased) schedule(key string, typ domain.StepType) events.Event {
	return events.MustNew(events.StepScheduled, events.StepScheduledPayload{
		StepKey: key, StepID: uuid.Must(uuid.NewV7()), StepType: typ, Name: "t",
		// jsonb reorders these keys and respaces them.
		Input: json.RawMessage(`{"zz":1,"a":[1,2]}`), IdempotencyKey: l.run.String() + ":" + key,
	})
}

// Random worker steps, with cancel requests, approvals, tool results,
// reconciliations, limit resumes and messages written by others in between.
func TestIncrementalStateMatchesJournal(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	started := events.MustNew(events.RunStarted, events.RunStartedPayload{WorkerID: "w"})
	for seed := range uint64(6) {
		r := rand.New(rand.NewPCG(seed, 2))
		l := newLeased(t, e)
		l.append(started)
		resume := func() { l.append(started) } // the next claim
		cancelled := false
		for n := range 25 {
			key := fmt.Sprintf("s%d", n+1)
			ref := events.StepRefPayload{StepKey: key}
			out := json.RawMessage(`{"z":  "é", "a":1.50,"a":2}`)
			completed := events.MustNew(events.StepCompleted, events.StepCompletedPayload{
				StepKey: key, Output: out, Usage: &events.Usage{InputTokens: 3, CostUSD: 0.001}})
			if !cancelled && r.IntN(10) == 0 {
				if _, err := st.RequestCancel(ctx, e.tenant, l.run, "x"); err != nil {
					t.Fatal(err)
				}
				cancelled = true
			}
			switch r.IntN(6) {
			case 0: // a plain model step
				l.append(l.schedule(key, domain.StepLLMCall))
				l.append(events.MustNew(events.StepStarted, ref))
				l.append(completed)
			case 1: // approval decided by someone else
				l.append(l.schedule(key, domain.StepToolCall))
				approval := uuid.Must(uuid.NewV7())
				l.append(
					events.MustNew(events.ApprovalRequested, events.ApprovalRequestedPayload{ApprovalID: approval, StepKey: key, Tool: "t"}),
					events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: "approval_required"}))
				if err := st.DecideApproval(ctx, e.tenant, l.run, approval, true, "go", "me"); err != nil {
					t.Fatal(err)
				}
				resume()
				l.append(events.MustNew(events.StepStarted, ref))
				l.append(completed)
			case 2: // result from a tool worker
				l.append(l.schedule(key, domain.StepToolCall))
				l.append(events.MustNew(events.StepStarted, ref))
				agentName := e.run(l.run).AgentName
				next, err := st.AppendWithTasks(ctx, e.tenant, l.run, &l.token, l.state,
					[]events.Event{events.MustNew(events.RunWaiting, events.ReasonPayload{Reason: "tool:" + key})},
					[]store.NewTask{{StepKey: key, Queue: "inc", Tool: key, Input: json.RawMessage(`{}`), IdempotencyKey: l.run.String() + key}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				l.state = next
				l.check()
				task, err := st.ClaimTask(ctx, e.tenant, "tw", []string{"inc"},
					[]store.AgentTool{{Agent: agentName, Tool: key}}, time.Minute)
				if err != nil || task == nil {
					t.Fatalf("claim task: %v %v", task, err)
				}
				if err := st.CompleteTask(ctx, e.tenant, task.ID, task.FencingToken, out); err != nil {
					t.Fatal(err)
				}
				resume()
			case 3: // unknown outcome, reconciled by a person
				l.append(l.schedule(key, domain.StepToolCall))
				l.append(events.MustNew(events.StepStarted, ref))
				l.append(events.MustNew(events.StepUnknown, ref),
					events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: "reconciliation_required"}))
				if _, err := st.Reconcile(ctx, e.tenant, l.run, key, store.ReconcileCompleted, out, ""); err != nil {
					t.Fatal(err)
				}
				resume()
			case 4: // suspended by a limit and resumed with a new one
				l.append(events.MustNew(events.RunSuspended, events.ReasonPayload{Reason: "limit_exceeded:max_steps"}))
				steps := 100 + n
				if _, err := st.Resume(ctx, e.tenant, l.run, &events.Limits{MaxSteps: &steps}); err != nil {
					t.Fatal(err)
				}
				resume()
			case 5: // a conversation message
				l.append(events.MustNew(events.AgentReplied, events.AgentRepliedPayload{StepKey: key, Text: "hi"}),
					events.MustNew(events.RunWaiting, events.ReasonPayload{Reason: events.WaitingForMessage}))
				if err := st.SendMessage(ctx, e.tenant, l.run, "more", "me"); err != nil {
					t.Fatal(err)
				}
				resume()
			}
		}
		l.append(events.MustNew(events.RunCancelled, events.ReasonPayload{}))
	}
}

// A rolled-back append, or one the caller believes failed, leaves the known
// state usable.
func TestAppendFailureKeepsKnownState(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	l := newLeased(t, e)
	l.append(events.MustNew(events.RunStarted, events.RunStartedPayload{}))
	l.append(l.schedule("a", domain.StepLLMCall))
	known, before, length := l.state, exported(l.state), l.journalLen()
	start := events.MustNew(events.StepStarted, events.StepRefPayload{StepKey: "a"})
	unchanged := func() {
		t.Helper()
		if exported(known) != before {
			t.Fatal("known state changed")
		}
		if n := l.journalLen(); n != length {
			t.Fatalf("journal has %d events, want %d", n, length)
		}
	}

	// The second event is invalid: the first one is rolled back with it.
	got, err := st.AppendEventsFrom(ctx, e.tenant, l.run, &l.token, known,
		[]events.Event{start, events.MustNew(events.RunResumed, nil)})
	if got != nil || !errors.Is(err, events.ErrInvalidEvent) {
		t.Fatalf("state=%v err=%v", got, err)
	}
	unchanged()
	// The database fails after the new state was computed.
	got, err = st.AppendWithTasks(ctx, e.tenant, l.run, &l.token, known, []events.Event{start},
		[]store.NewTask{{StepKey: "a", Queue: "q", Tool: "t", Input: json.RawMessage(`not json`), IdempotencyKey: "a"}}, nil)
	if got != nil || err == nil {
		t.Fatalf("state=%v err=%v", got, err)
	}
	unchanged()
	l.append(start)

	// As after a commit whose outcome was lost: known is behind the journal.
	l.state = known
	l.append(events.MustNew(events.StepCompleted, events.StepCompletedPayload{StepKey: "a", Output: json.RawMessage(`1`)}))

	// A state that is ahead of the journal, or of another run, is not trusted.
	ahead := l.state.Clone()
	ev := l.schedule("never-written", domain.StepLLMCall)
	ev.Sequence = ahead.LastSequence + 1
	if err := ahead.Apply(ev); err != nil {
		t.Fatal(err)
	}
	l.state = ahead
	l.append(l.schedule("b", domain.StepLLMCall))
	other := newLeased(t, e)
	other.append(events.MustNew(events.RunStarted, events.RunStartedPayload{}))
	l.state = other.state
	l.append(events.MustNew(events.StepStarted, events.StepRefPayload{StepKey: "b"}))
}

// The fencing check comes before anything the caller knows.
func TestIncrementalAppendIsFenced(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	l := newLeased(t, e)
	l.append(events.MustNew(events.RunStarted, events.RunStartedPayload{}))
	l.append(l.schedule("a", domain.StepLLMCall))
	known, before, length := l.state, exported(l.state), l.journalLen()

	if _, err := st.Pool.Exec(ctx, `UPDATE runs SET fencing_token = fencing_token + 1 WHERE id = $1`, l.run); err != nil {
		t.Fatal(err)
	}
	_, err := st.AppendEventsFrom(ctx, e.tenant, l.run, &l.token, known,
		[]events.Event{events.MustNew(events.StepStarted, events.StepRefPayload{StepKey: "a"})})
	if !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("err = %v", err)
	}
	if exported(known) != before || l.journalLen() != length {
		t.Fatal("a fenced append changed something")
	}
}

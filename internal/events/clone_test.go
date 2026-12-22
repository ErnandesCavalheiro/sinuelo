package events

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
)

// dump renders every exported field, following pointers, with raw JSON byte
// for byte.
func dump(v any) string {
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

// randomEvent proposes any event type on any step; Apply decides which are
// legal.
func randomEvent(r *rand.Rand, s *RunState) Event {
	key := fmt.Sprintf("s%d", len(s.Steps)+1)
	approval := uuid.New()
	if len(s.Steps) > 0 && r.IntN(5) > 0 {
		st := s.Steps[len(s.Steps)-1-r.IntN(min(3, len(s.Steps)))]
		key = st.Key
		if st.Approval != nil {
			approval = st.Approval.ID
		}
	}
	info := ErrorInfo{Code: "c", Message: "m"}
	ref := StepRefPayload{StepKey: key}
	options := []func() Event{
		func() Event { return MustNew(RunStarted, nil) },
		func() Event { return MustNew(RunResumed, ReasonPayload{}) },
		func() Event { return MustNew(RunWaiting, ReasonPayload{Reason: WaitingForMessage}) },
		func() Event { return MustNew(MessageReceived, MessageReceivedPayload{Text: "hi"}) },
		func() Event { return MustNew(RunSuspended, ReasonPayload{Reason: "limit_exceeded:max_steps"}) },
		func() Event { return MustNew(RunLimitsUpdated, RunLimitsUpdatedPayload{}) },
		func() Event { return MustNew(RunRecovered, RunRecoveredPayload{}) },
		func() Event { return MustNew(RunCancelRequested, ReasonPayload{}) },
		func() Event { return MustNew(AgentReplied, AgentRepliedPayload{Text: "ok"}) },
		func() Event { return MustNew(ConversationEnded, nil) },
		func() Event {
			typ := domain.StepLLMCall
			if r.IntN(2) == 0 {
				typ = domain.StepToolCall
			}
			return MustNew(StepScheduled, StepScheduledPayload{StepKey: key, StepID: uuid.New(), StepType: typ, IdempotencyKey: key})
		},
		func() Event { return MustNew(StepStarted, ref) },
		func() Event {
			return MustNew(StepCompleted, StepCompletedPayload{StepKey: key, Output: json.RawMessage(`{"a":1}`), Usage: &Usage{CostUSD: 0.5}})
		},
		func() Event { return MustNew(StepRetryScheduled, StepRetryScheduledPayload{StepKey: key, Error: info}) },
		func() Event { return MustNew(StepFailed, StepFailedPayload{StepKey: key, Error: info}) },
		func() Event { return MustNew(StepUnknown, ref) },
		func() Event { return MustNew(StepRequeued, ref) },
		func() Event {
			return MustNew(ApprovalRequested, ApprovalRequestedPayload{ApprovalID: uuid.New(), StepKey: key})
		},
		func() Event {
			return MustNew(ApprovalDecided, ApprovalDecidedPayload{ApprovalID: approval, StepKey: key, Decision: ApprovalApproved})
		},
		// Rarely: these end the run.
		func() Event {
			if r.IntN(30) == 0 {
				return MustNew(RunFailed, RunFailedPayload{Error: info})
			}
			if r.IntN(30) == 0 {
				return MustNew(RunCancelled, ReasonPayload{})
			}
			return MustNew(StepStarted, ref)
		},
	}
	return options[r.IntN(len(options))]()
}

// A state advanced clone by clone equals a replay of the whole journal, and
// no earlier state, the discarded ones included, is changed by it.
func TestCloneMatchesReplay(t *testing.T) {
	for seed := range uint64(40) {
		r := rand.New(rand.NewPCG(seed, 1))
		j := newJournal(t)
		state := j.reduce()
		type snapshot struct {
			state *RunState
			dump  string
		}
		var old []snapshot
		for range 150 {
			old = append(old, snapshot{state, dump(state)})
			next := state.Clone()
			journal := slices.Clone(j.evs)
			for range 1 + r.IntN(4) {
				for range 60 { // find a legal event
					e := randomEvent(r, next)
					e.RunID, e.Sequence, e.CreatedAt = j.run, next.LastSequence+1, j.evs[0].CreatedAt
					if next.Clone().Apply(e) != nil {
						continue
					}
					if err := next.Apply(e); err != nil {
						t.Fatalf("seed %d: %v", seed, err)
					}
					journal = append(journal, e)
					break
				}
			}
			full, err := Reduce(j.run, journal)
			if err != nil {
				t.Fatalf("seed %d: %v", seed, err)
			}
			if got, want := dump(next), dump(full); got != want {
				t.Fatalf("seed %d: incremental differs from replay\n got %s\nwant %s", seed, got, want)
			}
			dirty := map[string]bool{}
			for _, st := range next.DirtySteps() {
				dirty[st.Key] = true
			}
			for _, st := range next.Steps {
				if got, ok := next.Step(st.Key); !ok || got != st {
					t.Fatalf("seed %d: index does not match step %s", seed, st.Key)
				}
				was, ok := state.Step(st.Key)
				if (!ok || dump(was) != dump(st)) && !dirty[st.Key] {
					t.Fatalf("seed %d: step %s changed but is not dirty", seed, st.Key)
				}
			}
			if r.IntN(5) == 0 {
				continue // rolled back: keep the old state and journal
			}
			state, j.evs = next, journal
		}
		for i, s := range old {
			if dump(s.state) != s.dump {
				t.Fatalf("seed %d: state %d changed after being cloned", seed, i)
			}
		}
	}
}

// The original may also take events after a clone without affecting it.
func TestOriginalStaysIndependentOfClone(t *testing.T) {
	j := newJournal(t).add(RunStarted, RunStartedPayload{}).schedule("a")
	base := j.reduce()
	clone := base.Clone()
	want := dump(clone)
	for _, e := range []Event{
		MustNew(StepStarted, StepRefPayload{StepKey: "a"}),
		MustNew(StepScheduled, StepScheduledPayload{StepKey: "b", StepID: uuid.New(), StepType: domain.StepLLMCall, IdempotencyKey: "b"}),
	} {
		e.Sequence = base.LastSequence + 1
		if err := base.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	if dump(clone) != want {
		t.Fatal("clone changed")
	}
	if _, ok := clone.Step("b"); ok {
		t.Fatal("clone sees a step added to the original")
	}
}

func BenchmarkCloneAndAppend(b *testing.B) {
	for _, steps := range []int{10, 1000, 10000} {
		b.Run(fmt.Sprint(steps), func(b *testing.B) {
			j := &journal{run: uuid.New()}
			j.add(RunCreated, RunCreatedPayload{}).add(RunStarted, RunStartedPayload{})
			for i := range steps {
				k := fmt.Sprintf("llm:%d", i)
				j.schedule(k).add(StepStarted, StepRefPayload{StepKey: k}).
					add(StepCompleted, StepCompletedPayload{StepKey: k, Output: json.RawMessage(`1`)})
			}
			s, err := Reduce(j.run, j.evs)
			if err != nil {
				b.Fatal(err)
			}
			e := MustNew(StepScheduled, StepScheduledPayload{StepKey: "x", StepID: uuid.New(), StepType: domain.StepLLMCall, IdempotencyKey: "x"})
			e.Sequence = s.LastSequence + 1
			b.ReportAllocs()
			for b.Loop() {
				c := s.Clone()
				if err := c.Apply(e); err != nil {
					b.Fatal(err)
				}
				_ = c.DirtySteps()
				_ = c.StepsCompleted()
			}
		})
	}
}

// Resuming a run by hand clears the provider waits of its steps, which a
// clone shares.
func TestCloneUnchangedByUserResume(t *testing.T) {
	s := NewRunState(uuid.New())
	apply := func(s *RunState, e Event) {
		t.Helper()
		e.Sequence = s.LastSequence + 1
		if err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	apply(s, MustNew(RunCreated, RunCreatedPayload{}))
	apply(s, MustNew(RunStarted, nil))
	apply(s, MustNew(StepScheduled, StepScheduledPayload{StepKey: "a", StepID: uuid.New(), StepType: domain.StepLLMCall, IdempotencyKey: "a"}))
	apply(s, MustNew(StepStarted, StepRefPayload{StepKey: "a"}))
	apply(s, MustNew(StepRetryScheduled, StepRetryScheduledPayload{StepKey: "a", Error: ErrorInfo{Code: "rate_limited"}}))
	apply(s, MustNew(RunSuspended, ReasonPayload{Reason: "limit_exceeded:max_duration"}))

	c := s.Clone()
	apply(c, MustNew(RunResumed, ReasonPayload{Reason: "user_resumed"}))
	if st, _ := c.Step("a"); st.Throttled != 0 {
		t.Fatal("the resumed state kept the wait")
	}
	if st, _ := s.Step("a"); st.Throttled != 1 || st.ThrottledSince == nil {
		t.Fatal("resuming a clone changed the original")
	}
}

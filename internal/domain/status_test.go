package domain

import "testing"

func TestTerminalRunStatesHaveNoExits(t *testing.T) {
	for _, s := range []RunStatus{RunCompleted, RunFailed, RunCancelled} {
		for _, to := range []RunStatus{RunPending, RunRunning, RunWaiting, RunSuspended, RunCompleted, RunFailed, RunCancelled} {
			if s.CanTransitionTo(to) {
				t.Errorf("%s -> %s must be forbidden", s, to)
			}
		}
	}
}

func TestRunTransitions(t *testing.T) {
	allowed := [][2]RunStatus{
		{RunPending, RunRunning}, {RunRunning, RunCompleted}, {RunRunning, RunWaiting},
		{RunWaiting, RunPending}, {RunSuspended, RunPending}, {RunSuspended, RunCancelled},
		{RunRunning, RunPending}, // lease recovery
	}
	for _, p := range allowed {
		if !p[0].CanTransitionTo(p[1]) {
			t.Errorf("%s -> %s should be allowed", p[0], p[1])
		}
	}
	forbidden := [][2]RunStatus{
		{RunPending, RunCompleted}, {RunSuspended, RunRunning}, {RunWaiting, RunCompleted},
	}
	for _, p := range forbidden {
		if p[0].CanTransitionTo(p[1]) {
			t.Errorf("%s -> %s should be forbidden", p[0], p[1])
		}
	}
}

func TestStepTerminalStatesHaveNoExits(t *testing.T) {
	all := []StepStatus{StepPending, StepReady, StepRunning, StepRetrying, StepCompleted, StepFailed, StepCancelled, StepUnknown}
	for _, s := range []StepStatus{StepCompleted, StepFailed, StepCancelled} {
		for _, to := range all {
			if s.CanTransitionTo(to) {
				t.Errorf("%s -> %s must be forbidden", s, to)
			}
		}
	}
}

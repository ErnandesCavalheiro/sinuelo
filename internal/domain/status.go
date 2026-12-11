// Package domain holds the core execution vocabulary: run/step states and
// the transitions allowed between them (docs/decisions.md D3).
package domain

import "fmt"

type RunStatus string

const (
	RunPending   RunStatus = "PENDING"
	RunRunning   RunStatus = "RUNNING"
	RunWaiting   RunStatus = "WAITING"   // internal: waiting on a tool, retry or timer
	RunSuspended RunStatus = "SUSPENDED" // waiting on a human
	RunCompleted RunStatus = "COMPLETED"
	RunFailed    RunStatus = "FAILED"
	RunCancelled RunStatus = "CANCELLED"
)

var runTransitions = map[RunStatus][]RunStatus{
	RunPending:   {RunRunning, RunCancelled},
	RunRunning:   {RunPending, RunWaiting, RunSuspended, RunCompleted, RunFailed, RunCancelled},
	RunWaiting:   {RunPending, RunSuspended, RunCancelled},
	RunSuspended: {RunPending, RunCancelled},
}

func (s RunStatus) Terminal() bool {
	return s == RunCompleted || s == RunFailed || s == RunCancelled
}

func (s RunStatus) CanTransitionTo(to RunStatus) bool {
	for _, t := range runTransitions[s] {
		if t == to {
			return true
		}
	}
	return false
}

func (s RunStatus) Valid() bool {
	switch s {
	case RunPending, RunRunning, RunWaiting, RunSuspended, RunCompleted, RunFailed, RunCancelled:
		return true
	}
	return false
}

type StepStatus string

const (
	StepPending   StepStatus = "PENDING"
	StepReady     StepStatus = "READY"
	StepRunning   StepStatus = "RUNNING"
	StepRetrying  StepStatus = "RETRYING"
	StepCompleted StepStatus = "COMPLETED"
	StepFailed    StepStatus = "FAILED"
	StepCancelled StepStatus = "CANCELLED"
	StepUnknown   StepStatus = "UNKNOWN" // may have happened externally; needs reconciliation
)

var stepTransitions = map[StepStatus][]StepStatus{
	StepPending:  {StepReady, StepRunning, StepCancelled},
	StepReady:    {StepRunning, StepFailed, StepCancelled}, // FAILED: approval rejected
	StepRunning:  {StepReady, StepRetrying, StepCompleted, StepFailed, StepUnknown, StepCancelled},
	StepRetrying: {StepReady, StepRunning, StepFailed, StepCancelled},
	StepUnknown:  {StepReady, StepCompleted, StepFailed, StepCancelled},
}

func (s StepStatus) Terminal() bool {
	return s == StepCompleted || s == StepFailed || s == StepCancelled
}

func (s StepStatus) CanTransitionTo(to StepStatus) bool {
	for _, t := range stepTransitions[s] {
		if t == to {
			return true
		}
	}
	return false
}

type StepType string

const (
	StepLLMCall  StepType = "LLM_CALL"
	StepToolCall StepType = "TOOL_CALL"
	StepApproval StepType = "APPROVAL"
	StepTimer    StepType = "TIMER"
	StepInternal StepType = "INTERNAL"
)

func (t StepType) Valid() bool {
	switch t {
	case StepLLMCall, StepToolCall, StepApproval, StepTimer, StepInternal:
		return true
	}
	return false
}

// TransitionError reports a state change the state machine forbids.
type TransitionError struct {
	Entity string
	From   string
	To     string
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("invalid %s transition %s -> %s", e.Entity, e.From, e.To)
}

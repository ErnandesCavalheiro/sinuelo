// Package events defines the run journal: immutable events and their payloads.
package events

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
)

type Type string

const (
	RunCreated         Type = "RUN_CREATED"
	RunStarted         Type = "RUN_STARTED"
	RunWaiting         Type = "RUN_WAITING"
	RunSuspended       Type = "RUN_SUSPENDED"
	RunResumed         Type = "RUN_RESUMED"
	RunRecovered       Type = "RUN_RECOVERED"
	RunCompleted       Type = "RUN_COMPLETED"
	RunFailed          Type = "RUN_FAILED"
	RunCancelRequested Type = "RUN_CANCEL_REQUESTED"
	RunCancelled       Type = "RUN_CANCELLED"

	StepScheduled      Type = "STEP_SCHEDULED"
	StepStarted        Type = "STEP_STARTED"
	StepCompleted      Type = "STEP_COMPLETED"
	StepFailed         Type = "STEP_FAILED"
	StepRetryScheduled Type = "STEP_RETRY_SCHEDULED"
	StepUnknown        Type = "STEP_UNKNOWN"
	StepRequeued       Type = "STEP_REQUEUED"
	// StepDispatched: the running step was handed to tool workers, or to the
	// clock (a sleep). It no longer depends on the run's lease.
	StepDispatched Type = "STEP_DISPATCHED"

	ApprovalRequested Type = "APPROVAL_REQUESTED"
	ApprovalDecided   Type = "APPROVAL_DECIDED"
	RunLimitsUpdated  Type = "RUN_LIMITS_UPDATED"

	// Conversations: a run of an agent with "conversation": true stays open
	// between messages instead of completing after each reply.
	AgentReplied      Type = "AGENT_REPLIED"
	MessageReceived   Type = "MESSAGE_RECEIVED"
	ConversationEnded Type = "CONVERSATION_ENDED"
)

// WaitingForMessage is the RUN_WAITING reason of a conversation that has
// replied and waits for the next message.
const WaitingForMessage = "message"

// Reasons a run is parked after the worker, not one of its steps, failed.
const (
	// WorkerError: executing the run returned an unexpected error. As a
	// RUN_WAITING reason it is a backoff; as a RUN_SUSPENDED reason, the limit
	// of consecutive errors was reached.
	WorkerError = "worker_error"
	// DatabaseUnavailable: the worker lost the database. Not the run's fault,
	// so it does not count towards the limit.
	DatabaseUnavailable = "database_unavailable"
)

// Event is one immutable journal entry. Sequence is per run, starting at 1.
type Event struct {
	ID        int64           `json:"id"`
	RunID     uuid.UUID       `json:"run_id"`
	Sequence  int64           `json:"sequence"`
	Type      Type            `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

// New builds an unsequenced event; the store assigns RunID/Sequence on append.
func New(t Type, payload any) (Event, error) {
	if payload == nil {
		payload = struct{}{}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return Event{}, err
	}
	return Event{Type: t, Payload: b}, nil
}

// MustNew is New for payloads that always marshal (plain structs).
func MustNew(t Type, payload any) Event {
	e, err := New(t, payload)
	if err != nil {
		panic(err)
	}
	return e
}

// ---- Payloads ----

type Limits struct {
	MaxSteps           *int     `json:"max_steps,omitempty"`
	MaxCost            *float64 `json:"max_cost,omitempty"`
	MaxDurationSeconds *int     `json:"max_duration_seconds,omitempty"`
}

type RunCreatedPayload struct {
	AgentID      uuid.UUID       `json:"agent_id"`
	AgentVersion int             `json:"agent_version"`
	Input        json.RawMessage `json:"input"`
	Limits       Limits          `json:"limits"`
	// MaxParallelTools is how many tool calls of the run may be in progress
	// at once. Absent in runs created before it existed: one at a time.
	MaxParallelTools int `json:"max_parallel_tools,omitempty"`
}

type RunStartedPayload struct {
	WorkerID     string `json:"worker_id"`
	FencingToken int64  `json:"fencing_token"`
}

type ReasonPayload struct {
	Reason string     `json:"reason,omitempty"`
	Until  *time.Time `json:"until,omitempty"`
	Error  *ErrorInfo `json:"error,omitempty"` // what went wrong, for WorkerError
}

type RunRecoveredPayload struct {
	PreviousWorker string `json:"previous_worker"`
	FencingToken   int64  `json:"fencing_token"`
	Reason         string `json:"reason,omitempty"`
}

type AgentRepliedPayload struct {
	StepKey string `json:"step_key"`
	Text    string `json:"text"`
}

type MessageReceivedPayload struct {
	Text string `json:"text"`
	From string `json:"from,omitempty"`
}

type RunCompletedPayload struct {
	Output json.RawMessage `json:"output"`
}

type ErrorInfo struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
}

type RunFailedPayload struct {
	Error ErrorInfo `json:"error"`
}

type StepScheduledPayload struct {
	StepKey        string          `json:"step_key"`
	StepID         uuid.UUID       `json:"step_id"`
	StepType       domain.StepType `json:"step_type"`
	Name           string          `json:"name"`
	Input          json.RawMessage `json:"input,omitempty"`
	IdempotencyKey string          `json:"idempotency_key"`
}

type StepRefPayload struct {
	StepKey string `json:"step_key"`
	Reason  string `json:"reason,omitempty"`
}

// Usage is what one model call consumed. InputTokens is the whole prompt, the
// tokens written to or read from the provider's cache included, which the two
// Cache fields break out (both are absent from journals older than them).
type Usage struct {
	Provider          string  `json:"provider,omitempty"`
	Model             string  `json:"model,omitempty"`
	InputTokens       int     `json:"input_tokens,omitempty"`
	OutputTokens      int     `json:"output_tokens,omitempty"`
	CacheWriteTokens  int     `json:"cache_write_tokens,omitempty"`
	CacheReadTokens   int     `json:"cache_read_tokens,omitempty"`
	CostUSD           float64 `json:"cost_usd,omitempty"`
	LatencyMS         int64   `json:"latency_ms,omitempty"`
	ProviderRequestID string  `json:"provider_request_id,omitempty"`
}

type StepCompletedPayload struct {
	StepKey string          `json:"step_key"`
	Output  json.RawMessage `json:"output"`
	Usage   *Usage          `json:"usage,omitempty"`
}

type StepFailedPayload struct {
	StepKey string    `json:"step_key"`
	Error   ErrorInfo `json:"error"`
}

// IsThrottle reports whether an error code means the model provider asked to
// be called later: it is over a rate limit or out of capacity, which passes.
func IsThrottle(code string) bool { return code == "rate_limited" || code == "overloaded" }

type StepRetryScheduledPayload struct {
	StepKey string    `json:"step_key"`
	RetryAt time.Time `json:"retry_at"`
	Error   ErrorInfo `json:"error"`
}

type StepDispatchedPayload struct {
	StepKey string     `json:"step_key"`
	Until   *time.Time `json:"until,omitempty"` // a sleep's deadline; absent for a tool task
}

type ApprovalRequestedPayload struct {
	ApprovalID uuid.UUID       `json:"approval_id"`
	StepKey    string          `json:"step_key"`
	Tool       string          `json:"tool"`
	Input      json.RawMessage `json:"input,omitempty"`
}

const (
	ApprovalPending   = "PENDING"
	ApprovalApproved  = "APPROVED"
	ApprovalRejected  = "REJECTED"
	ApprovalCancelled = "CANCELLED"
)

type ApprovalDecidedPayload struct {
	ApprovalID uuid.UUID `json:"approval_id"`
	StepKey    string    `json:"step_key"`
	Decision   string    `json:"decision"` // APPROVED | REJECTED
	Comment    string    `json:"comment,omitempty"`
	DecidedBy  string    `json:"decided_by,omitempty"`
}

type RunLimitsUpdatedPayload struct {
	Limits Limits `json:"limits"`
}

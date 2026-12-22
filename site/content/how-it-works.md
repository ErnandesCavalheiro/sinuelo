## The boundary

Your application decides **what** the agent is: its model, its instructions, its tools. Sinuelo decides **how** it runs: which worker holds it, what has already happened, and what is safe to do next.

<!-- layers -->

An agent is configuration, versioned on the server. The loop of model calls and tool calls runs in Go workers. Your tools run in your own processes, in Python or TypeScript, or behind an HTTP endpoint. Each run keeps a copy of the configuration it started with, so changing an agent never changes a run in progress.

## The journal

Every run is a list of events that only grows: `RUN_CREATED`, `STEP_STARTED`, `STEP_COMPLETED`, `STEP_UNKNOWN` and so on. Run and step status are derived from those events and updated in the same transaction, so what you see always matches what happened.

A worker writes `STEP_STARTED` **before** it calls anything outside, and the result after. That one rule is what makes recovery possible: a step that started and has no result is a question with a known place to ask it.

Your code is never replayed. A finished step is read from the journal, so tools and prompts do not have to be deterministic.

A reply being written is the one thing outside the journal. The worker passes its text to the server through Postgres notifications, and the server sends it to whoever follows the run. It is a preview: if the worker dies, the client is told to discard it, and the journal gets only the complete reply, once.

## Leases

A run belongs to one worker at a time. The worker holds a 30-second lease and renews it every 10. Each claim raises the run's **fencing token**, and every write carries it. A worker that froze, lost its lease and woke up again finds that its token is old, and its write is refused.

Postgres is also the queue. Workers claim runs with `FOR UPDATE SKIP LOCKED` and wake up through `LISTEN/NOTIFY`. There is no broker to install.

## Recovery

When a lease expires, another worker takes the run and looks at the step that has no result. What it does depends on what that step was:

| Interrupted step | What Sinuelo does |
|---|---|
| Model call | Repeats it. The possible duplicate cost is accepted. |
| Tool marked idempotent | Repeats it with the same idempotency key. |
| Any other tool | Marks it `UNKNOWN` and pauses the run until a person says what happened. |

Tools are **not idempotent by default**. Forgetting to mark one costs you a question, not a second payment.

## Waiting

A run that waits holds no process. Approvals, sleeps, retries and conversations are rows in Postgres with a condition to wake up, so a run can wait minutes or weeks and survive every deploy in between.

## What Sinuelo is not

It is not an agent framework, a model gateway or an observability suite. It exports Prometheus metrics and OpenTelemetry traces for the tools you already have. Agents that bring their own loop, such as a LangGraph graph, do not run on it today.

The reasoning behind each choice is in the [architecture decisions](../docs/decisions.md).

# Comparison: moving an agent to Sinuelo

What does an adopter gain or lose in performance? The same agent runs on:

| Setup | What it is |
|---|---|
| `plain` | a loop on the Anthropic Python SDK in the application's process. No durability |
| `langgraph-async` | LangGraph with its Postgres checkpointer, durability `async`: the default of `invoke()` |
| `langgraph-sync` | the same with durability `sync`, its strongest |
| `sinuelo-sdk` | `sinuelo server`, one `sinuelo worker` and a Python tool worker, all with default settings |
| `sinuelo-http` | the same server and worker, with the tools behind HTTP instead |
| `sinuelo-ts` | as `sinuelo-sdk`, with the tool worker and the client on the TypeScript SDK |

DBOS and Temporal are not measured yet; [`bench/compare/setups/base.py`](../bench/compare/setups/base.py) says how to add them.

## Summary

Short version, current build, tools behind HTTP unless said otherwise. Sinuelo, like LangGraph, is slower than a plain loop in every timing of a single short run. Against LangGraph it wins some cases, ties others and loses the ones below.

**Where Sinuelo loses**

| Case | Sinuelo | LangGraph (async / sync) | Cause |
|---|---|---|---|
| Step with tools in a worker, p50 | Python 24.7 ms, TypeScript 22.2 | 9.7 / 10.6 ms | The run is handed over twice per call: task to the tool worker, result back, run claimed again. The SDK's language is not the cause |
| Step with HTTP tools, p50 | 11.5 ms | 9.7 / 10.6 ms | Several commits per step |
| A 10-step run, start to result | 141 ms (Python worker: 275, TypeScript: 247) | 113 / 123 ms | Start goes over HTTP and through the queue; several commits per step |
| Start request to first model call, p50 | 16 ms (every variant) | 5 / 8 ms | HTTP calls to register the agent and create the run, then a claim |
| 5 tool calls of 500 ms in one reply, step p50 | 526 ms (Python worker: 555, TypeScript: 554) | 514 / 515 ms | Each call is its own journaled step |
| Bytes sent to the model | 6% above the plain loop | 2.5% above | Mostly JSON wrapping. A string result is also sent JSON-encoded, with quotes and escapes ([`llm.go`](../internal/agent/llm.go)): text with many newlines or quotes costs more input tokens than in the other setups |

What we are changing about each of these is on the [roadmap](roadmap.md#closing-the-gaps-the-comparison-found).

**Where Sinuelo does better**

| Case | Sinuelo | LangGraph (async / sync) |
|---|---|---|
| 50 runs at once, instant model, runs/s | 21.2 (Python worker: 16.4, TypeScript: 15.9) | 9.3 / 8.8 |
| A 100-step run, start to result | 1,338 ms (Python worker: 2,738, TypeScript: 2,607, which are worse) | 1,578 / 1,722 ms |
| A 1000-step run, start to result (one run) | 24 s (Python worker: 42, TypeScript: 36) | 82 / 78 s |
| Last 20 steps of a 1000-step run, p50 (one run) | 27 ms (Python worker: 51, TypeScript: 42) | 82 / 127 ms |
| Data stored for a 100-step run | 366 KB (either worker: 449 KB) | 1.7 MB |
| Data stored for a 1000-step run | 3.7 MB (either worker: 4.5 MB) | 115 MB |
| After `kill -9` | finishes on its own about 35 s later | waits for the application to call it again |

**About the same:**

- 50 runs at once with a 1 s model: 4.14 runs/s (Python worker: 4.06, TypeScript: 4.09) against 4.09 / 4.04.

### What changed since the second comparison

Tool results and claims now read only the new events of a run ([`decisions.md`](decisions.md#kept-states)), and the TypeScript SDK is measured for the first time. The machine was about 20% slower than in the second session, so LangGraph of the same session is next to each.

| | Second | LangGraph then | Now | LangGraph now |
|---|---:|---:|---:|---:|
| A 1000-step run, Python worker (one run) | 80 s | 66 s | **42 s** | 82 s |
| Last 20 steps of it, p50 | 122 ms | 74 ms | **51 ms** | 82 ms |
| A 100-step run, Python worker | 2,814 ms | 1,285 ms | 2,738 ms | 1,578 ms |
| One step of a 10-step run, Python worker, p50 | 19.9 ms | 8.0 ms | 24.7 ms | 9.7 ms |
| One step of a 10-step run, HTTP tools, p50 | 8.7 ms | 8.0 ms | 11.5 ms | 9.7 ms |

- **Long runs with a tool worker are now faster than LangGraph's.** They were slower.
- **Short runs did not get slower.** The two binaries run alternately in one session, 6 rounds of 10-step runs, give a step p50 of 12.4 ms before and 12.3 now with HTTP tools, and 24.6 and 23.1 with the Python worker.
- **The TypeScript worker costs about what the Python one does**, and writes the same number of rows. What is left is the hand-over: a call in a worker still parks the run and queues it again.

### What changed since the first comparison

Two of the causes found by the first comparison were removed, and the same setups were run again: the second comparison, on `e9b8450`. The sessions are not comparable in milliseconds (see [Limits](#limits)), so LangGraph of the same session is next to each.

| | First | LangGraph then | Second | LangGraph then |
|---|---:|---:|---:|---:|
| 50 runs at once with a 1 s model, default settings, runs/s | 0.86 (worker: 0.81) | 4.13 | **4.13** (worker: 4.11) | 4.12 |
| Last model reply to the client having the result, 10-step run, p50 | 34.0 ms (worker: 23.0) | 4.5 ms | **5.6 ms** (worker: 5.5) | 5.7 ms |
| A 10-step run, start to result | 126 ms (worker: 208) | 79 ms | 113 ms (worker: 219) | 91 ms |
| One step, p50 | 7.8 ms (worker: 16.8) | 6.7 ms | 8.7 ms (worker: 19.9) | 8.0 ms |

- **A worker takes 100 runs at a time by default** instead of 10. A run keeps its place while the model answers, so 10 places were the limit, not the machine.
- **The server tells a waiting client the moment the run ends**, instead of the client asking again and again.
- **The cost of a step did not change**, and was not expected to. In the 100-step run it looked 35 to 40% higher than in the first comparison, LangGraph 9%, so the old and the new binary were also run alternately in one session, 5 rounds: 11.8 ms before and 10.8 now with HTTP tools, 26.9 and 25.5 with the Python worker. The difference between the sessions was the machine.
- **The price of 100 places:** with 50 runs and a model that answers at once, runs share the machine instead of queueing. One step then takes 130 ms at the median with HTTP tools (28 before), while the total stays the same or better.

## Method

- **Model:** one local server speaking the Anthropic Messages API. Each reply depends only on the conversation. No provider is called. It waits 0 ms, to expose the overhead, or about 1 s (±20%, the same for every setup).
- **Timing:** the model server records when each request arrives and each reply leaves, so all setups are timed by one clock from outside. A *step* here is the time from a reply leaving to the next request arriving: parsing it, running the tool, persisting, and building the next request. *Over plain* subtracts the plain loop's figure of the same round.
- **Agent:** one system prompt, two tools (the same Python functions everywhere, and the same code in TypeScript for `sinuelo-ts`; they return about 250 bytes), one tool call per model reply.

  | Scenario | What runs |
  |---|---|
  | `steps` | 10 tool calls (11 model calls), 10 runs one after the other |
  | `long` | the same with 100 steps, one run per round, and once with 1000 |
  | `fanout` | one reply asking for 5 calls of a tool that takes 500 ms, 5 runs |
  | `concurrency` | 50 runs of 10 steps at once |
  | `*-delay` | the same with the 1 s model |

- **Fairness:** same Postgres, same tool code, a fresh database and fresh processes for every cell, warm-up runs thrown away, the order of the setups rotated and reversed between rounds, 3 rounds, median with the min and max. Nothing is tuned on either side: LangGraph has the default connection pool (4) and Sinuelo its default pool (max(4, CPUs) = 4).
- **LangGraph setup:** a `StateGraph` over `MessagesState`, `ChatAnthropic` with `cache_control`, `ToolNode`, and `AsyncPostgresSaver` on a `psycopg` pool, as its documentation shows ([source](../bench/compare/setups/langgraph_pg.py)). The durability modes are those of `langgraph/types.py`: `sync` persists before the next step starts, `async` while the next step runs, `exit` only when the graph ends (not measured). LangGraph's `DeltaChannel`, which stores less for long threads, is in beta and not used.
- **Prompt caching:** all setups ask for it the way their library offers it. The model server simulates what a provider's cache would read and write, counting bytes of JSON as a stand-in for tokens, without minimum sizes or expiry. It is not a measurement of a real provider.

**Versions and machine:** Intel(R) Xeon(R) Processor @ 2.10GHz, 4 CPUs, Linux; Python 3.13.18; Node 22.24.0; go1.27.5; Postgres 16.16 (shared_buffers 128MB, fsync and synchronous_commit on). Packages, pinned in [`requirements.txt`](../bench/compare/requirements.txt): anthropic 2.24.0, langgraph 1.3.5, langgraph-checkpoint-postgres 3.3.0, langchain-anthropic 1.9.2, langchain-core 1.9.6, psycopg 3.3.10, psycopg-pool 3.3.4, httpx 0.29.0, pydantic 2.14.4. Commit measured: `f35282d`, `main` after PR #25 (version 0.2.0). The crash checks were run on an earlier build. The first comparison measured `c1b69da`.

## Results

The first six tables are one session; the 1000-step run is another, right after it. Times in ms; the spread in parentheses is the min and max over 3 rounds.

### Current build

#### steps

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts |
|---|---:|---:|---:|---:|---:|---:|
| step p50 ms | 1.7 (1.6–1.8) | 9.7 (9.3–9.9) | 10.6 (10.6–10.9) | 24.7 (23.9–25.7) | 11.5 (11.2–12.9) | 22.2 (20.8–25.4) |
| step p95 ms | 2.2 (2.2–2.3) | 11.9 (10.9–12.3) | 12.3 (11.8–12.7) | 31.7 (30.5–32.0) | 15.2 (14.4–17.2) | 27.5 (27.3–31.8) |
| over plain p95 | 0.0 | 9.7 (8.6–10.1) | 10.0 (9.6–10.5) | 29.4 (28.3–29.8) | 13.0 (12.2–15.0) | 25.3 (25.1–29.5) |
| start→model p50 | 1.0 (0.9–1.0) | 5.0 (4.8–5.1) | 8.3 (8.0–8.4) | 16.5 (15.8–16.9) | 16.4 (14.9–17.0) | 15.6 (15.2–16.6) |
| run total p50 ms | 20 (20–21) | 113 (107–113) | 123 (121–124) | 275 (273–285) | 141 (139–161) | 247 (235–281) |
| last reply→result p50 | 0.5 (0.5–0.6) | 7.4 (7.1–7.5) | 4.9 (4.7–4.9) | 6.7 (6.7–7.3) | 6.3 (6.3–7.1) | 5.9 (5.4–6.7) |
| runs/s | 49.67 (46.97–50.14) | 8.83 (8.73–9.42) | 8.17 (7.96–8.17) | 3.60 (3.51–3.62) | 6.96 (6.21–7.22) | 3.96 (3.48–4.17) |
| DB rows/run | 0 | 89 | 89 | 138 | 88 | 138 |
| DB data B/run | 0 | 76,218 (76,203–76,244) | 76,209 (76,187–76,252) | 47,874 (47,860–47,902) | 39,565 (39,380–39,615) | 47,879 (47,846–47,907) |
| DB disk B/run | 0 | 126,157 (125,338–127,795) | 126,157 (124,518–126,976) | 118,784 (117,965–118,784) | 190,874 (190,054–191,693) | 118,784 (117,146–119,603) |
| sent to model B/run | 37,521 | 38,456 | 38,456 | 39,915 | 39,915 | 39,882 |
| cache write B/run | 5,045 | 5,215 | 5,215 | 5,085 | 5,085 | 5,084 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 |

#### long

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts |
|---|---:|---:|---:|---:|---:|---:|
| step p50 ms | 3.3 (3.1–3.3) | 14.7 (13.6–15.3) | 17.0 (16.0–18.4) | 26.1 (23.5–26.1) | 12.3 (11.9–13.2) | 25.2 (24.6–26.0) |
| step p95 ms | 4.9 (4.8–5.5) | 21.5 (19.1–22.7) | 22.6 (21.4–25.4) | 33.1 (28.6–33.9) | 16.6 (15.0–16.7) | 30.4 (30.0–31.9) |
| over plain p95 | 0.0 | 16.7 (14.2–17.2) | 17.7 (16.6–19.9) | 27.6 (23.8–29.0) | 11.8 (9.5–11.8) | 25.1 (25.0–27.0) |
| start→model p50 | 1.2 (1.1–1.3) | 7.4 (5.5–8.2) | 12.1 (11.1–13.1) | 23.8 (23.0–26.8) | 26.7 (25.3–27.1) | 24.0 (23.3–27.0) |
| run total p50 ms | 483 (460–499) | 1,578 (1,479–1,649) | 1,722 (1,644–1,861) | 2,738 (2,442–2,829) | 1,338 (1,270–1,409) | 2,607 (2,575–2,695) |
| last reply→result p50 | 1.0 (0.9–1.0) | 38.6 (30.4–43.6) | 8.7 (7.2–8.7) | 6.8 (6.1–9.6) | 6.8 (5.6–8.7) | 8.4 (8.2–8.6) |
| runs/s | 2.07 (2.01–2.18) | 0.63 (0.61–0.68) | 0.58 (0.54–0.61) | 0.37 (0.35–0.41) | 0.75 (0.71–0.79) | 0.38 (0.37–0.39) |
| DB rows/run | 0 | 809 | 809 | 1,308 | 808 | 1,308 |
| DB data B/run | 0 | 1,685,409 (1,683,119–1,686,017) | 1,685,693 (1,683,170–1,687,021) | 448,832 (448,664–448,888) | 365,786 (365,618–365,926) | 448,832 (448,776–448,888) |
| DB disk B/run | 0 | 2,252,800 (2,236,416–2,252,800) | 2,244,608 (2,244,608–2,260,992) | 1,146,880 | 1,875,968 | 1,146,880 (1,146,880–1,155,072) |
| sent to model B/run | 2,588,042 | 2,673,892 | 2,673,892 | 2,742,131 | 2,742,131 | 2,741,828 |
| cache write B/run | 49,997 | 51,697 | 51,697 | 50,397 | 50,397 | 50,394 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 |
| steps 6–25 p50 ms | 2.6 (1.8–2.6) | 9.8 (9.6–12.0) | 11.9 (11.1–12.8) | 24.2 (23.9–25.5) | 11.2 (9.6–12.1) | 23.0 (22.2–24.8) |
| last 20 steps p50 ms | 4.5 (4.2–5.2) | 18.5 (18.0–20.5) | 21.3 (20.1–22.9) | 26.0 (23.2–27.0) | 13.1 (12.2–14.9) | 26.3 (26.2–28.2) |

#### fanout

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts |
|---|---:|---:|---:|---:|---:|---:|
| step p50 ms | 504.1 (504.1–504.5) | 514.2 (512.5–514.5) | 515.0 (514.6–515.9) | 555.2 (553.4–558.9) | 525.7 (521.2–526.0) | 554.2 (548.1–557.4) |
| step p95 ms | 504.6 (504.3–504.8) | 514.6 (513.1–516.1) | 516.0 (515.1–516.8) | 568.6 (566.4–569.9) | 525.9 (525.9–532.3) | 561.8 (557.6–563.6) |
| over plain p95 | 0.0 | 9.8 (8.7–11.6) | 11.7 (10.6–12.1) | 64.1 (61.6–65.5) | 21.5 (21.4–27.5) | 57.5 (53.1–58.8) |
| start→model p50 | 1.4 | 5.3 (5.3–6.6) | 9.5 (9.2–9.6) | 17.1 (15.6–19.8) | 17.7 (15.8–18.4) | 17.3 (15.5–19.6) |
| run total p50 ms | 507 | 527 (524–527) | 529 (529–531) | 586 (575–586) | 550 (544–556) | 581 (569–582) |
| last reply→result p50 | 1.1 (1.0–1.2) | 5.8 (5.5–7.1) | 5.0 (5.0–5.1) | 6.8 (6.2–7.0) | 6.5 (6.2–6.7) | 6.5 (5.3–7.4) |
| runs/s | 1.97 | 1.90 (1.90–1.91) | 1.89 (1.88–1.89) | 1.71 (1.70–1.72) | 1.81 (1.80–1.83) | 1.71 (1.71–1.75) |
| DB rows/run | 0 | 17 | 17 | 45 | 32 | 45 |
| DB data B/run | 0 | 13,614 (13,606–13,626) | 13,602 (13,601–13,613) | 17,063 (17,048–17,064) | 14,294 (14,291–14,294) | 17,063 |
| DB disk B/run | 0 | 63,898 (63,898–65,536) | 63,898 | 119,603 (119,603–121,242) | 106,496 | 121,242 (119,603–121,242) |
| sent to model B/run | 4,084 | 4,169 | 4,169 | 4,344 | 4,344 | 4,338 |
| cache write B/run | 2,571 | 2,656 | 2,656 | 2,591 | 2,591 | 2,591 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 |

#### concurrency

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts |
|---|---:|---:|---:|---:|---:|---:|
| step p50 ms | 83.6 (70.9–96.4) | 341.4 (321.7–350.3) | 505.0 (498.5–530.9) | 57.1 (54.8–59.8) | 164.4 (156.7–167.1) | 52.6 (51.7–56.5) |
| step p95 ms | 104.8 (81.0–108.5) | 581.4 (573.4–609.1) | 562.4 (540.1–578.0) | 95.1 (84.7–101.8) | 209.0 (184.6–214.1) | 93.9 (92.4–106.7) |
| over plain p95 | 0.0 | 500.4 (464.9–504.3) | 459.1 (457.5–469.5) | -3.0 (-23.8–14.1) | 104.2 (103.6–105.6) | 1.9 (-14.6–11.4) |
| start→model p50 | 51.1 (40.3–62.3) | 132.4 (115.1–135.1) | 262.5 (254.5–295.4) | 1,229.0 (1,129.2–1,348.9) | 404.6 (378.9–406.6) | 1,283.6 (1,262.2–1,364.8) |
| run total p50 ms | 929 (768–1,019) | 5,340 (5,145–5,484) | 5,627 (5,480–5,705) | 1,926 (1,859–1,960) | 2,119 (1,959–2,189) | 1,871 (1,825–2,016) |
| last reply→result p50 | 16.0 (12.0–19.5) | 1,557.2 (1,549.1–1,631.2) | 238.0 (233.6–238.4) | 12.3 (12.2–13.5) | 35.5 (35.4–38.3) | 12.4 (11.4–13.8) |
| runs/s | 51.38 (47.06–62.47) | 9.30 (9.05–9.65) | 8.82 (8.70–9.05) | 16.36 (15.23–16.67) | 21.22 (20.60–22.78) | 15.88 (14.77–16.43) |
| DB rows/run | 0 | 89 | 89 | 138 | 88 | 138 |
| DB data B/run | 0 | 76,353 (76,350–76,370) | 76,372 (76,371–76,377) | 47,720 (47,718–47,770) | 39,353 (39,303–39,453) | 47,764 (47,691–47,766) |
| DB disk B/run | 0 | 105,349 (105,185–105,513) | 104,694 (104,530–105,513) | 88,637 (88,146–88,801) | 102,564 (100,925–102,728) | 89,129 (87,982–89,129) |
| sent to model B/run | 37,521 | 38,456 | 38,456 | 39,915 | 39,915 | 39,882 |
| cache write B/run | 4,985 | 5,155 | 5,155 | 5,025 | 5,025 | 5,025 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 |

#### steps-delay

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts |
|---|---:|---:|---:|---:|---:|---:|
| step p50 ms | 3.5 (3.4–3.6) | 10.7 (10.0–10.8) | 13.3 (13.0–13.6) | 29.3 (29.2–29.5) | 14.9 (14.8–15.0) | 29.1 (27.1–30.3) |
| step p95 ms | 4.3 (4.0–4.6) | 11.6 (11.3–11.8) | 14.8 (14.5–16.2) | 36.7 (36.6–38.0) | 19.7 (18.2–20.3) | 34.7 (34.6–39.5) |
| over plain p95 | 0.0 | 7.3 | 10.9 (10.2–11.7) | 32.7 (32.0–33.7) | 15.1 (14.2–16.0) | 30.7 (30.1–35.2) |
| start→model p50 | 1.4 (1.3–1.6) | 6.7 (6.7–6.8) | 10.4 (9.6–11.1) | 19.6 (18.6–22.7) | 22.2 (22.0–24.2) | 23.8 (20.4–25.3) |
| run total p50 ms | 11,140 (10,705–11,290) | 11,216 (10,787–11,370) | 11,251 (10,818–11,405) | 11,426 (10,998–11,573) | 11,283 (10,867–11,433) | 11,416 (11,004–11,577) |
| last reply→result p50 | 1.5 (1.3–1.6) | 6.9 (6.5–7.5) | 6.6 (6.4–8.0) | 9.0 (7.8–9.3) | 8.1 (7.8–8.5) | 8.8 (8.3–8.8) |
| runs/s | 0.09 | 0.09 | 0.09 | 0.09 | 0.09 | 0.09 |
| DB rows/run | 0 | 89 | 89 | 138 | 88 | 138 |
| DB data B/run | 0 | 76,432 (76,402–76,500) | 76,376 (76,358–76,451) | 47,920 | 39,740 | 47,920 |
| DB disk B/run | 0 | 221,184 (212,992–225,280) | 221,184 (221,184–225,280) | 307,200 (303,104–307,200) | 327,680 (327,680–335,872) | 307,200 (286,720–307,200) |
| sent to model B/run | 37,554 | 38,489 | 38,489 | 39,948 | 39,948 | 39,915 |
| cache write B/run | 5,346 | 5,516 | 5,516 | 5,386 | 5,386 | 5,384 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 |

#### concurrency-delay

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts |
|---|---:|---:|---:|---:|---:|---:|
| step p50 ms | 3.3 (3.3–3.5) | 17.5 (16.4–18.1) | 20.2 (18.9–21.1) | 25.4 (24.7–27.2) | 12.7 (12.3–13.4) | 24.6 (23.4–25.0) |
| step p95 ms | 5.9 (5.7–6.6) | 66.2 (50.3–72.9) | 74.4 (60.9–88.6) | 40.1 (35.5–46.2) | 17.3 (16.5–19.4) | 36.0 (35.9–36.7) |
| over plain p95 | 0.0 | 60.3 (44.6–66.3) | 68.5 (55.2–81.9) | 34.4 (28.9–40.3) | 10.7 (10.6–13.7) | 30.0 (29.4–31.0) |
| start→model p50 | 26.9 (22.2–27.0) | 130.6 (125.4–134.2) | 228.5 (223.0–237.4) | 197.3 (183.5–203.0) | 179.0 (172.9–206.4) | 167.1 (156.9–172.8) |
| run total p50 ms | 11,030 (11,020–11,122) | 11,371 (11,355–11,425) | 11,521 (11,453–11,589) | 11,430 (11,391–11,550) | 11,299 (11,295–11,392) | 11,397 (11,391–11,504) |
| last reply→result p50 | 1.6 (1.5–1.6) | 6.9 (6.8–7.1) | 6.6 (6.4–6.8) | 7.1 (6.7–7.6) | 7.3 (7.2–7.9) | 7.2 (6.4–7.6) |
| runs/s | 4.21 (4.16–4.22) | 4.09 (4.08–4.14) | 4.04 (4.01–4.09) | 4.06 (4.04–4.10) | 4.14 (4.07–4.15) | 4.09 (4.04–4.14) |
| DB rows/run | 0 | 89 | 89 | 138 | 88 | 138 |
| DB data B/run | 0 | 76,409 (76,396–76,420) | 76,401 (76,397–76,460) | 47,920 | 39,740 | 47,920 |
| DB disk B/run | 0 | 105,185 (105,021–106,004) | 105,677 (105,185–106,004) | 91,095 (90,440–91,423) | 91,423 (90,931–92,406) | 91,423 (90,604–91,914) |
| sent to model B/run | 37,554 | 38,489 | 38,489 | 39,948 | 39,948 | 39,915 |
| cache write B/run | 4,988 | 5,158 | 5,158 | 5,028 | 5,028 | 5,028 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 |

### One run of 1000 steps

**One run per setup**, not a median over rounds.

#### long

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts |
|---|---:|---:|---:|---:|---:|---:|
| step p50 ms | 18.8 | 50.8 | 67.4 | 38.0 | 20.4 | 33.2 |
| step p95 ms | 38.4 | 97.1 | 136.8 | 51.8 | 29.4 | 44.0 |
| over plain p95 | 0.0 | 58.7 | 98.4 | 13.4 | -9.0 | 5.6 |
| start→model p50 | 1.5 | 8.8 | 9.6 | 24.2 | 24.8 | 24.0 |
| run total p50 ms | 22,466 | 82,238 | 77,788 | 41,506 | 23,989 | 36,378 |
| last reply→result p50 | 5.0 | 21,701.2 | 33.9 | 10.3 | 8.8 | 9.0 |
| runs/s | 0.04 | 0.01 | 0.01 | 0.02 | 0.04 | 0.03 |
| DB rows/run | 0 | 8,009 | 8,009 | 13,008 | 8,008 | 13,008 |
| DB data B/run | 0 | 114,555,394 | 114,546,224 | 4,499,829 | 3,663,675 | 4,499,773 |
| DB disk B/run | 0 | 121,462,784 | 121,389,056 | 7,626,752 | 15,556,608 | 7,487,488 |
| sent to model B/run | 249,792,943 | 258,301,443 | 258,301,443 | 264,383,482 | 264,383,482 | 264,380,479 |
| cache write B/run | 496,398 | 513,398 | 513,398 | 500,398 | 500,398 | 500,395 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 |
| steps 6–25 p50 ms | 2.4 | 11.5 | 11.4 | 26.7 | 11.8 | 22.7 |
| last 20 steps p50 ms | 37.7 | 82.1 | 127.3 | 50.9 | 27.0 | 42.2 |

## Guarantees after a crash

Observed, not assumed: [`bench/compare/crash.py`](../bench/compare/crash.py) runs 4 tool calls, `kill -9`s the application's processes at a chosen moment, starts them again against the same database and counts what was repeated. Raw results: [`crash.json`](../bench/compare/results/crash.json).

| Fault | Setup | What it takes to finish | Model calls (5 needed) | Tool effects (repeated) | Effects while the store was stalled |
|---|---|---|---:|---:|---:|
| kill-in-tool | plain | the application starts over | 7 | 6 (2) | – |
| kill-in-tool | langgraph-async | the application calls invoke(None) again | 5 | 5 (1) | – |
| kill-in-tool | langgraph-sync | the application calls invoke(None) again | 5 | 5 (1) | – |
| kill-in-tool | sinuelo-sdk | nothing: finished on its own in 35 s | 5 | 5 (1) | – |
| kill-in-tool | sinuelo-sdk (tool not idempotent) | a person reconciles the step | 2 | 2 (0) | – |
| kill-in-tool | sinuelo-http | nothing: finished on its own in 34 s | 5 | 5 (1) | – |
| kill-in-tool | sinuelo-http (tool not idempotent) | a person reconciles the step | 2 | 2 (0) | – |
| kill-in-model | plain | the application starts over | 8 | 6 (2) | – |
| kill-in-model | langgraph-async | the application calls invoke(None) again | 6 | 4 (0) | – |
| kill-in-model | langgraph-sync | the application calls invoke(None) again | 6 | 4 (0) | – |
| kill-in-model | sinuelo-sdk | nothing: finished on its own in 36 s | 6 | 4 (0) | – |
| kill-in-model | sinuelo-http | nothing: finished on its own in 36 s | 6 | 4 (0) | – |
| store-stalled | langgraph-async | the application calls invoke(None) again | 9 | 7 (3) | 3 |
| store-stalled | langgraph-sync | the application calls invoke(None) again | 6 | 4 (0) | 0 |
| store-stalled | sinuelo-sdk | nothing: finished on its own in 33 s | 6 | 4 (0) | 0 |
| store-stalled | sinuelo-http | nothing: finished on its own in 33 s | 6 | 4 (0) | 0 |

Read with these notes:

- **LangGraph** persists, but nothing restarts a thread by itself: the application must know it was interrupted and call `invoke(None)` with its `thread_id`. The node that was running is run again, so a tool call in flight happens twice. In `store-stalled`, `async` went on for 3 tool calls that were never persisted and ran them again after the restart; `sync` ran none.
- **Sinuelo** notices a dead worker when its 30 s lease expires (`SINUELO_LEASE_DURATION`), so it recovers without help but not quickly. A tool call in flight is repeated only if the tool is declared idempotent; otherwise, the default, the step becomes `UNKNOWN` and waits for a person. A model call in flight is paid twice, as in every setup.
- **The plain loop** loses everything and repeats every effect when started over.
- The check kills processes, not the machine or Postgres, and each tool call in it is alone in its reply. A crash in the middle of parallel calls was not compared.

## What each does that the others do not

The times above do not buy the same things.

- **Sinuelo** does, on top of persisting the run: an HTTP API with tenants and keys; a queue with leases, fencing tokens and heartbeats, so another worker takes over a dead one's run without being asked; retries of model and tool calls; a record that a call's outcome is unknown, with a person to reconcile it, instead of repeating a non-idempotent call; approvals; tools in other processes and languages; Prometheus metrics, traces and a web UI. That is also why a run costs two more processes and an HTTP hop to start.
- **LangGraph** runs inside the application, with no server to operate. It keeps a checkpoint per superstep, which allows resuming from, inspecting or forking an earlier point of a thread, and it has graphs, interrupts and token streaming, which this comparison does not exercise. Sinuelo has token streaming too.
- **The plain loop** does none of this and is the fastest.

## Against the roadmap's budget

| Target | Result | |
|---|---|---|
| Overhead per step at low load, p95 ≤ 50 ms | 13.0 ms (HTTP tools), 29.4 ms (Python worker), 25.3 ms (TypeScript worker) over the plain loop | **met** |
| Step 1000 against step 10, p50 ≤ 1.5× | HTTP tools: 11.8 → 27.0 ms (2.3×). These times include building and sending a request that grows with the run, which takes the plain loop from 2.4 to 38 ms. The runtime alone met the target at the median in [`benchmark.md`](benchmark.md#long-runs). Python worker: 26.7 → 50.9 ms (1.9×), TypeScript: 22.7 → 42.2 ms (1.9×) | **not settled here** (one run) |
| Time to first token added, p95 ≤ 100 ms | not compared here. Measured alone: met one run at a time, not always with 20 or 50 at once ([`decisions.md`](decisions.md#token-streaming)) | **not measured here** |
| N parallel tool calls: the slowest plus the overhead | 5 × 500 ms take 526 ms (HTTP), 555 ms (worker) | **met** up to `max_parallel_tools` (10) |
| Input tokens at full price no more than a direct loop with caching | none outside a cache breakpoint; cache writes within 1% of the plain loop in the simulation | **met in simulation**; not checked with a provider, and string results cost a little more (above) |

## Limits

- One machine with 4 CPUs. Its speed differs between sessions: the same LangGraph scenario was up to 25% slower in the second session than in the first, and about 20% slower again in this one. That is why numbers from different sessions are compared only next to LangGraph's. The load average before each cell is in the raw files.
- One Python client process drives each setup. LangGraph and the plain loop execute the agent in that process, so at 50 runs at once they share one CPU core; Sinuelo's worker is a separate Go process. A deployment with several application processes would change the concurrency figures for all.
- Postgres is local, with default settings. A remote database adds a round trip to every write, and the setups make different numbers of them; not measured.
- The fake model answers with the whole reply at once, also when Sinuelo asks it to stream. Reading a real stream costs the worker about 65 µs of CPU per piece of text ([`decisions.md`](decisions.md#token-streaming)), which is not in these numbers. It returns tiny usage numbers and never fails. Rate limits and retries are not measured.
- Request bytes and the cache simulation stand in for tokens and billing; neither was checked against a real provider.
- Database size: *data* is the sum of the stored column values of live rows; *disk* includes indexes, TOAST and dead rows, and at a few runs is coarse (pages of 8 KB).

## Reproducing

Needs Go, Python 3.11+, Node 20+ and a Postgres whose user may create databases. See [`bench/compare/README.md`](../bench/compare/README.md).

```sh
./bench/compare/run.sh --quick                                          # about a minute
./bench/compare/run.sh --long-steps 100                                 # every scenario, about 20 minutes
./bench/compare/run.sh --scenarios long --long-steps 1000 --rounds 1    # 1000 steps, about 5 minutes
./bench/compare/run.sh crash
python3 bench/compare/compare.py --report bench/compare/results/full-after-24.json  # needs the virtualenv
```

Raw results are in [`bench/compare/results`](../bench/compare/results), each with its commit and machine: `full-after-24.json` and `long-1000-after-24.json` are the tables above, and `crash.json` the crash checks. `full-after-21.json` and `long-1000-after-21.json` are the second comparison. The others are the first comparison: `full-after-13.json` (default settings), `slow-model-10.json` and `slow-model-100.json` (1 s model with 10 and 100 runs per worker), `concurrency-100.json`, `full-before-13.json` and `long-1000.json`.

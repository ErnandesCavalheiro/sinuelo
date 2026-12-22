# Comparison: moving an agent to Sinuelo

What does an adopter gain or lose in performance? The same agent runs on:

| Setup | What it is |
|---|---|
| `plain` | a loop on the Anthropic Python SDK in the application's process. No durability |
| `langgraph-async` | LangGraph with its Postgres checkpointer, durability `async`: the default of `invoke()` |
| `langgraph-sync` | the same with durability `sync`, its strongest |
| `sinuelo-sdk` | `sinuelo server`, one `sinuelo worker` and a Python tool worker, all with default settings |
| `sinuelo-http` | the same server and worker, with the tools behind HTTP instead |

DBOS and Temporal are not measured yet; [`bench/compare/setups/base.py`](../bench/compare/setups/base.py) says how to add them.

## Summary

Short version, current build, tools behind HTTP unless said otherwise. Sinuelo, like LangGraph, is slower than a plain loop in every timing of a single short run. Against LangGraph it wins some cases, ties others and loses the ones below.

**Where Sinuelo loses**

| Case | Sinuelo | LangGraph (async / sync) | Cause |
|---|---|---|---|
| Step with tools in the Python worker, p50 | 19.9 ms | 8.0 / 9.1 ms | The run is handed over twice per call: task to the tool worker, result back, run claimed again |
| Step ~1000 of a run, tools in the Python worker (one run) | 122 ms (25 ms at the start) | 74 / 104 ms (9 / 10 ms) | The whole journal is replayed twice per tool call: when the result arrives ([`tasks.go`](../internal/store/tasks.go)) and when the run is claimed again ([`leases.go`](../internal/store/leases.go)) |
| A 10-step run, start to result | 113 ms (worker: 219) | 91 / 106 ms | Start goes over HTTP and through the queue; several commits per step |
| Start request to first model call, p50 | 15 ms (worker: 12) | 4 / 7 ms | HTTP calls to register the agent and create the run, then a claim |
| 5 tool calls of 500 ms in one reply, step p50 | 521 ms (worker: 547) | 511 / 514 ms | Each call is its own journaled step |
| Bytes sent to the model | 6% above the plain loop | 2.5% above | Mostly JSON wrapping. A string result is also sent JSON-encoded, with quotes and escapes ([`llm.go`](../internal/agent/llm.go)): text with many newlines or quotes costs more input tokens than in the other setups |

What we are changing about each of these is on the [roadmap](roadmap.md#closing-the-gaps-the-comparison-found).

**Where Sinuelo does better**

| Case | Sinuelo | LangGraph (async / sync) |
|---|---|---|
| 50 runs at once, instant model, runs/s | 27.6 (worker: 18.1) | 12.2 / 11.2 |
| A 100-step run, start to result | 1,179 ms (worker: 2,814, which is worse) | 1,285 / 1,387 ms |
| A 1000-step run, start to result (one run) | 19 s (worker: 80 s, which is worse) | 66 / 62 s |
| Data stored for a 100-step run | 365 KB (worker: 448 KB) | 1.7 MB |
| Data stored for a 1000-step run | 3.7 MB (worker: 4.5 MB) | 114 MB |
| After `kill -9` | finishes on its own about 35 s later | waits for the application to call it again |

**About the same:**

- 50 runs at once with a 1 s model: 4.13 runs/s (worker: 4.11) against 4.12 / 4.11.
- One step with HTTP tools at low load: p50 8.7 ms against 8.0 / 9.1. At p95 it adds 10.7 ms to the plain loop, against 7.6 / 8.9.

### What changed since the first comparison

Two of the causes found by the first comparison were removed, and the same setups were run again. The sessions are not comparable in milliseconds (see [Limits](#limits)), so LangGraph of the same session is next to each.

| | Before | LangGraph then | Now | LangGraph now |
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
- **Agent:** one system prompt, two tools (the same Python functions everywhere; they return about 250 bytes), one tool call per model reply.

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

**Versions and machine:** Intel(R) Xeon(R) Processor @ 2.10GHz, 4 CPUs, Linux; Python 3.13.18; go1.27.5; Postgres 16.16 (shared_buffers 128MB, fsync and synchronous_commit on). Packages, pinned in [`requirements.txt`](../bench/compare/requirements.txt): anthropic 2.24.0, langgraph 1.3.5, langgraph-checkpoint-postgres 3.3.0, langchain-anthropic 1.9.2, langchain-core 1.9.6, psycopg 3.3.10, psycopg-pool 3.3.4, httpx 0.29.0, pydantic 2.14.4. Commit measured: `e9b8450`, the same code as `main` after PR #21. The crash checks were run on an earlier build. "Before" in the table above is `c1b69da`.

## Results

The first six tables are one session; the 1000-step run is another, right after it. Times in ms; the spread in parentheses is the min and max over 3 rounds.

### Current build

#### steps

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 1.5 (1.4–1.5) | 8.0 (7.1–8.2) | 9.1 (8.9–9.2) | 19.9 (18.4–22.6) | 8.7 (8.2–12.1) |
| step p95 ms | 1.7 (1.6–1.8) | 9.4 (8.8–10.6) | 10.5 (10.4–10.8) | 25.1 (22.4–30.9) | 12.3 (11.8–16.9) |
| over plain p95 | 0.0 | 7.6 (7.0–9.0) | 8.9 (8.6–9.1) | 23.5 (20.6–29.1) | 10.7 (10.1–15.1) |
| start→model p50 | 0.8 (0.8–0.9) | 4.0 (3.7–4.5) | 7.2 (7.2–7.4) | 12.3 (11.0–14.0) | 14.6 (12.3–15.8) |
| run total p50 ms | 18 (17–18) | 91 (84–95) | 106 (102–106) | 219 (204–257) | 113 (101–150) |
| last reply→result p50 | 0.5 (0.4–0.5) | 5.7 (5.5–6.0) | 4.2 (3.9–4.5) | 5.5 (5.1–6.2) | 5.6 (4.6–6.9) |
| runs/s | 56.32 (55.21–58.24) | 10.85 (10.35–12.01) | 9.48 (9.43–9.75) | 4.51 (3.92–4.85) | 8.85 (6.75–9.55) |
| DB rows/run | 0 | 89 | 89 | 138 | 88 |
| DB data B/run | 0 | 76,216 (76,208–76,255) | 76,202 (76,199–76,252) | 47,412 (47,311–47,602) | 38,929 (38,927–39,285) |
| DB disk B/run | 0 | 126,157 (125,338–126,157) | 126,157 (124,518–126,157) | 118,784 (117,965–118,784) | 189,235 (189,235–190,874) |
| sent to model B/run | 37,521 | 38,456 | 38,456 | 39,915 | 39,915 |
| cache write B/run | 5,045 | 5,215 | 5,215 | 5,085 | 5,085 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 |

#### long

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 2.8 (2.7–3.0) | 11.2 (10.9–11.4) | 13.3 (12.2–13.8) | 27.3 (22.3–27.4) | 10.9 (10.4–11.1) |
| step p95 ms | 4.1 (3.7–4.6) | 16.5 (16.4–16.5) | 17.6 (16.8–17.8) | 33.4 (27.9–34.8) | 14.2 (12.6–14.4) |
| over plain p95 | 0.0 | 12.4 (12.0–12.7) | 13.5 (12.3–14.1) | 29.3 (24.2–30.3) | 9.6 (9.0–10.3) |
| start→model p50 | 1.0 (0.9–1.0) | 5.9 (5.3–6.4) | 9.6 (8.6–10.2) | 20.6 (19.6–26.8) | 19.4 (16.2–20.6) |
| run total p50 ms | 392 (370–416) | 1,285 (1,219–1,286) | 1,387 (1,302–1,414) | 2,814 (2,343–2,843) | 1,179 (1,106–1,189) |
| last reply→result p50 | 0.9 (0.6–0.9) | 82.6 (61.7–90.3) | 5.7 (5.4–5.8) | 5.6 (5.0–7.0) | 5.9 (5.2–7.1) |
| runs/s | 2.55 (2.40–2.70) | 0.78 (0.78–0.82) | 0.72 (0.71–0.77) | 0.36 (0.35–0.43) | 0.85 (0.84–0.90) |
| DB rows/run | 0 | 809 | 809 | 1,308 | 808 |
| DB data B/run | 0 | 1,684,020 (1,682,727–1,684,493) | 1,683,801 (1,683,178–1,686,087) | 448,244 (448,188–448,468) | 364,638 (364,582–364,750) |
| DB disk B/run | 0 | 2,252,800 (2,244,608–2,252,800) | 2,244,608 (2,244,608–2,269,184) | 1,155,072 (1,146,880–1,155,072) | 1,867,776 |
| sent to model B/run | 2,588,042 | 2,673,892 | 2,673,892 | 2,742,131 | 2,742,131 |
| cache write B/run | 49,997 | 51,697 | 51,697 | 50,397 | 50,397 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 |
| steps 6–25 p50 ms | 1.9 (1.8–2.0) | 8.4 (7.9–8.9) | 9.7 (9.4–10.5) | 24.9 (19.3–26.1) | 10.7 (10.0–11.5) |
| last 20 steps p50 ms | 3.7 (3.5–3.7) | 14.8 (14.4–15.3) | 16.1 (16.0–17.0) | 30.8 (24.1–32.9) | 12.3 (10.2–12.3) |

#### fanout

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 503.7 (503.7–503.9) | 511.1 (511.0–512.6) | 514.3 (512.0–514.9) | 546.7 (540.6–554.7) | 520.7 (520.6–521.1) |
| step p95 ms | 504.0 (503.8–504.2) | 512.0 (511.6–514.7) | 514.6 (512.3–515.2) | 559.0 (552.7–564.6) | 525.6 (524.9–527.1) |
| over plain p95 | 0.0 | 8.0 (7.7–10.5) | 10.6 (8.5–11.1) | 55.0 (48.9–60.4) | 21.4 (21.0–23.0) |
| start→model p50 | 1.2 (1.2–1.3) | 4.9 (4.6–5.1) | 7.8 (6.0–9.0) | 12.8 (12.1–14.9) | 15.1 (14.8–17.0) |
| run total p50 ms | 506 (506–507) | 522 (521–523) | 528 (523–528) | 567 (559–575) | 542 (541–545) |
| last reply→result p50 | 1.1 (1.1–1.2) | 5.1 (4.9–5.5) | 4.8 (3.9–5.0) | 6.1 (4.8–6.4) | 5.3 (5.1–6.8) |
| runs/s | 1.97 (1.97–1.98) | 1.92 (1.91–1.92) | 1.89 (1.89–1.91) | 1.76 (1.73–1.78) | 1.84 |
| DB rows/run | 0 | 17 | 17 | 45 | 32 |
| DB data B/run | 0 | 13,616 (13,605–13,618) | 13,607 (13,606–13,609) | 16,999 (16,978–17,041) | 14,263 (14,253–14,270) |
| DB disk B/run | 0 | 63,898 | 63,898 | 121,242 (119,603–122,880) | 106,496 |
| sent to model B/run | 4,084 | 4,169 | 4,169 | 4,344 | 4,344 |
| cache write B/run | 2,571 | 2,656 | 2,656 | 2,591 | 2,591 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 |

#### concurrency

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 64.9 (64.3–65.2) | 264.8 (254.2–271.8) | 402.5 (396.1–460.3) | 47.6 (44.1–50.6) | 130.2 (121.4–131.0) |
| step p95 ms | 71.6 (71.3–74.4) | 423.7 (415.4–438.0) | 440.4 (439.0–501.8) | 81.6 (71.1–91.2) | 160.1 (148.4–161.4) |
| over plain p95 | 0.0 | 352.1 (344.0–363.6) | 368.8 (367.7–427.4) | 7.3 (-0.5–19.9) | 85.7 (76.7–90.0) |
| start→model p50 | 35.4 (33.7–36.3) | 97.1 (96.4–97.2) | 210.2 (187.0–229.1) | 1,142.4 (1,075.1–1,187.4) | 327.5 (312.7–343.1) |
| run total p50 ms | 689 (689–693) | 4,074 (4,019–4,310) | 4,445 (4,263–5,013) | 1,708 (1,553–1,721) | 1,629 (1,568–1,698) |
| last reply→result p50 | 11.6 (11.2–12.5) | 1,261.0 (1,135.5–1,367.1) | 194.4 (181.3–201.8) | 9.8 (9.4–11.0) | 28.0 (27.2–31.5) |
| runs/s | 69.69 (69.40–70.08) | 12.18 (11.51–12.35) | 11.15 (9.89–11.64) | 18.09 (17.80–19.34) | 27.61 (26.48–28.39) |
| DB rows/run | 0 | 89 | 89 | 138 | 88 |
| DB data B/run | 0 | 76,336 (76,335–76,337) | 76,364 (76,354–76,367) | 47,602 (47,542–47,606) | 39,061 (39,057–39,075) |
| DB disk B/run | 0 | 105,349 (104,858–105,513) | 105,021 (103,547–105,185) | 88,474 (88,146–89,129) | 102,072 (101,417–102,728) |
| sent to model B/run | 37,521 | 38,456 | 38,456 | 39,915 | 39,915 |
| cache write B/run | 4,985 | 5,155 | 5,155 | 5,025 | 5,025 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 |

#### steps-delay

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 2.9 (2.9–3.1) | 8.9 (8.6–9.1) | 12.0 (11.4–12.5) | 25.1 (23.4–25.5) | 13.0 (12.5–13.9) |
| step p95 ms | 3.9 (3.8–4.2) | 9.9 (9.9–10.1) | 13.3 (12.5–14.2) | 34.1 (27.4–35.5) | 16.3 (15.3–18.7) |
| over plain p95 | 0.0 | 6.1 (5.7–6.2) | 9.5 (8.3–10.3) | 30.2 (23.3–31.7) | 12.4 (11.5–14.5) |
| start→model p50 | 1.2 (1.2–1.3) | 5.2 (4.6–6.3) | 9.1 (8.6–9.7) | 16.8 (16.6–18.1) | 20.4 (15.4–22.2) |
| run total p50 ms | 11,137 (10,700–11,282) | 11,202 (10,768–11,348) | 11,238 (10,807–11,377) | 11,381 (10,945–11,507) | 11,255 (10,821–11,421) |
| last reply→result p50 | 1.2 (1.2–1.4) | 6.3 (5.8–6.3) | 6.1 (5.8–6.5) | 7.4 (7.2–8.0) | 7.3 (7.1–9.5) |
| runs/s | 0.09 | 0.09 | 0.09 | 0.09 | 0.09 |
| DB rows/run | 0 | 89 | 89 | 138 | 88 |
| DB data B/run | 0 | 76,428 (76,384–76,440) | 76,395 (76,348–76,400) | 47,920 | 39,740 |
| DB disk B/run | 0 | 225,280 (221,184–225,280) | 221,184 (217,088–233,472) | 303,104 (290,816–307,200) | 327,680 (323,584–331,776) |
| sent to model B/run | 37,554 | 38,489 | 38,489 | 39,948 | 39,948 |
| cache write B/run | 5,346 | 5,516 | 5,516 | 5,386 | 5,386 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 |

#### concurrency-delay

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 2.6 (2.4–2.7) | 11.5 (11.2–13.7) | 14.0 (14.0–16.6) | 19.2 (18.8–22.5) | 10.5 (9.8–11.5) |
| step p95 ms | 4.7 (4.2–4.8) | 43.2 (37.5–63.0) | 45.3 (30.9–57.2) | 26.0 (25.9–30.3) | 14.5 (14.3–16.2) |
| over plain p95 | 0.0 | 38.5 (33.2–58.2) | 41.0 (26.2–52.3) | 21.7 (21.2–25.4) | 10.1 (9.8–11.3) |
| start→model p50 | 23.0 (20.0–26.0) | 110.0 (108.2–121.3) | 187.7 (180.7–194.4) | 124.3 (120.7–154.5) | 134.3 (132.0–144.9) |
| run total p50 ms | 11,021 (11,009–11,114) | 11,278 (11,222–11,327) | 11,378 (11,338–11,460) | 11,329 (11,322–11,407) | 11,232 (11,227–11,308) |
| last reply→result p50 | 1.2 (1.1–1.3) | 5.9 (5.7–6.8) | 5.1 (5.1–6.1) | 5.7 (5.0–6.1) | 5.5 (5.5–6.6) |
| runs/s | 4.22 (4.17–4.23) | 4.12 (4.11–4.18) | 4.11 (4.07–4.13) | 4.11 (4.07–4.13) | 4.13 (4.13–4.15) |
| DB rows/run | 0 | 89 | 89 | 138 | 88 |
| DB data B/run | 0 | 76,420 (76,409–76,458) | 76,394 (76,393–76,420) | 47,920 | 39,740 |
| DB disk B/run | 0 | 105,349 (105,185–105,513) | 105,349 (104,694–105,349) | 87,491 (85,033–90,604) | 100,925 (90,276–107,315) |
| sent to model B/run | 37,554 | 38,489 | 38,489 | 39,948 | 39,948 |
| cache write B/run | 4,988 | 5,158 | 5,158 | 5,028 | 5,028 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 |

### One run of 1000 steps

**One run per setup**, not a median over rounds.

#### long

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 13.8 | 41.6 | 59.3 | 72.0 | 15.6 |
| step p95 ms | 25.0 | 79.0 | 101.8 | 122.5 | 24.2 |
| over plain p95 | 0.0 | 54.0 | 76.8 | 97.4 | -0.8 |
| start→model p50 | 1.4 | 6.2 | 8.1 | 20.1 | 19.8 |
| run total p50 ms | 16,302 | 66,104 | 61,822 | 80,237 | 18,877 |
| last reply→result p50 | 2.7 | 17,280.1 | 31.2 | 7.2 | 7.8 |
| runs/s | 0.06 | 0.02 | 0.02 | 0.01 | 0.05 |
| DB rows/run | 0 | 8,009 | 8,009 | 13,008 | 8,008 |
| DB data B/run | 0 | 114,441,709 | 114,485,293 | 4,499,577 | 3,662,443 |
| DB disk B/run | 0 | 121,389,056 | 121,315,328 | 7,569,408 | 11,059,200 |
| sent to model B/run | 249,792,943 | 258,301,443 | 258,301,443 | 264,383,482 | 264,383,482 |
| cache write B/run | 496,398 | 513,398 | 513,398 | 500,398 | 500,398 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 |
| steps 6–25 p50 ms | 1.8 | 9.4 | 10.0 | 24.7 | 10.9 |
| last 20 steps p50 ms | 26.4 | 74.0 | 104.3 | 121.7 | 22.8 |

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
| Overhead per step at low load, p95 ≤ 50 ms | 10.7 ms (HTTP tools), 23.5 ms (Python worker) over the plain loop | **met** |
| Step 1000 against step 10, p50 ≤ 1.5× | HTTP tools: 10.9 → 22.8 ms (2.1×). These times include building and sending a request that grows with the run, which takes the plain loop from 1.8 to 26 ms. The runtime alone met the target at the median in [`benchmark.md`](benchmark.md#long-runs). Python worker: 25 → 122 ms (4.9×) | **not met for worker tools; not settled here for HTTP tools** (one run) |
| Time to first token added, p95 ≤ 100 ms | not compared here. Measured alone: met one run at a time, not always with 20 or 50 at once ([`decisions.md`](decisions.md#token-streaming)) | **not measured here** |
| N parallel tool calls: the slowest plus the overhead | 5 × 500 ms take 521 ms (HTTP), 547 ms (worker) | **met** up to `max_parallel_tools` (10) |
| Input tokens at full price no more than a direct loop with caching | none outside a cache breakpoint; cache writes within 1% of the plain loop in the simulation | **met in simulation**; not checked with a provider, and string results cost a little more (above) |

## Limits

- One machine with 4 CPUs. Its speed differs between sessions: the same LangGraph scenario was up to 25% slower in this session than in the first. That is why numbers from different sessions are compared only next to LangGraph's. The load average before each cell is in the raw files.
- One Python client process drives each setup. LangGraph and the plain loop execute the agent in that process, so at 50 runs at once they share one CPU core; Sinuelo's worker is a separate Go process. A deployment with several application processes would change the concurrency figures for all.
- Postgres is local, with default settings. A remote database adds a round trip to every write, and the setups make different numbers of them; not measured.
- The fake model answers with the whole reply at once, also when Sinuelo asks it to stream. Reading a real stream costs the worker about 65 µs of CPU per piece of text ([`decisions.md`](decisions.md#token-streaming)), which is not in these numbers. It returns tiny usage numbers and never fails. Rate limits and retries are not measured.
- Request bytes and the cache simulation stand in for tokens and billing; neither was checked against a real provider.
- Database size: *data* is the sum of the stored column values of live rows; *disk* includes indexes, TOAST and dead rows, and at a few runs is coarse (pages of 8 KB).

## Reproducing

Needs Go, Python 3.11+ and a Postgres whose user may create databases. See [`bench/compare/README.md`](../bench/compare/README.md).

```sh
./bench/compare/run.sh --quick                                          # about a minute
./bench/compare/run.sh --long-steps 100                                 # every scenario, about 15 minutes
./bench/compare/run.sh --scenarios long --long-steps 1000 --rounds 1    # 1000 steps, about 5 minutes
./bench/compare/run.sh crash
python3 bench/compare/compare.py --report bench/compare/results/full-after-21.json  # needs the virtualenv
```

Raw results are in [`bench/compare/results`](../bench/compare/results), each with its commit and machine: `full-after-21.json` and `long-1000-after-21.json` are the tables above, and `crash.json` the crash checks. The others are the first comparison: `full-after-13.json` (default settings), `slow-model-10.json` and `slow-model-100.json` (1 s model with 10 and 100 runs per worker), `concurrency-100.json`, `full-before-13.json` and `long-1000.json`.

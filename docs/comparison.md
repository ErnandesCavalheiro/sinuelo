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
| `sinuelo-*-before` | the same setups on the build of the second comparison, `e9b8450`, in the same session. Only in `steps` and `long` |

DBOS and Temporal are not measured yet; [`bench/compare/setups/base.py`](../bench/compare/setups/base.py) says how to add them.

## Summary

Short version, current build, tools behind HTTP unless said otherwise. Sinuelo, like LangGraph, is slower than a plain loop in every timing of a single short run. Against LangGraph it wins some cases, ties others and loses the ones below.

**Where Sinuelo loses**

| Case | Sinuelo | LangGraph (async / sync) | Cause |
|---|---|---|---|
| Step with tools in a worker, p50 | Python 23.7 ms, TypeScript 24.2 | 8.1 / 9.6 ms | The run is handed over twice per call: task to the tool worker, result back, run claimed again. The SDK's language is not the cause |
| Step with HTTP tools, p50 | 12.6 ms | 8.1 / 9.6 ms | Several commits per step |
| A 10-step run, start to result | 152 ms (Python worker: 271, TypeScript: 268) | 93 / 110 ms | Start goes over HTTP and through the queue; several commits per step |
| Start request to first model call, p50 | 17 ms (either worker: 16 to 17) | 5 / 8 ms | HTTP calls to register the agent and create the run, then a claim |
| 5 tool calls of 500 ms in one reply, step p50 | 522 ms (Python worker: 556, TypeScript: 543) | 513 / 515 ms | Each call is its own journaled step |
| Bytes sent to the model | 6% above the plain loop | 2.5% above | Mostly JSON wrapping. A string result is also sent JSON-encoded, with quotes and escapes ([`llm.go`](../internal/agent/llm.go)): text with many newlines or quotes costs more input tokens than in the other setups |

What we are changing about each of these is on the [roadmap](roadmap.md#closing-the-gaps-the-comparison-found).

**Where Sinuelo does better**

| Case | Sinuelo | LangGraph (async / sync) |
|---|---|---|
| 50 runs at once, instant model, runs/s | 23.6 (Python worker: 17.4, TypeScript: 16.4) | 9.9 / 9.6 |
| A 1000-step run, start to result | 24 s (Python worker: 39, TypeScript: 42) | 77 / 81 s |
| Last 20 steps of a 1000-step run, p50 | 29 ms (Python worker: 48, TypeScript: 51) | 79 / 127 ms |
| Data stored for a 100-step run | 366 KB (either worker: 449 KB) | 1.7 MB |
| Data stored for a 1000-step run | 3.7 MB (either worker: 4.5 MB) | 115 MB |
| After `kill -9` | finishes on its own about 35 s later | waits for the application to call it again |

**About the same:**

- 50 runs at once with a 1 s model: 4.11 runs/s (Python worker: 4.09, TypeScript: 4.08) against 4.11 / 4.08.
- A 100-step run with HTTP tools: 1,396 ms against 1,460 / 1,592. The rounds overlap. With a worker it takes longer: 2,503 ms in Python, 2,240 in TypeScript.

### What changed since the second comparison

Tool results and claims now read only the new events of a run ([`decisions.md`](decisions.md#kept-states)), and the TypeScript SDK is measured for the first time. The old build (`e9b8450`) ran in the same session as the new one and LangGraph, in the same rotation, so these numbers can be compared directly.

| Start to result, p50 (min–max) | Before | Now | LangGraph (async) |
|---|---:|---:|---:|
| 1000 steps, Python worker | 95 s (93–99) | **39 s** (39–41) | 77 s (76–77) |
| 100 steps, Python worker | 2,895 ms (2,661–3,451) | **2,503 ms** (2,074–2,716) | 1,460 ms (1,395–1,501) |
| 10 steps, Python worker | 259 ms (256–286) | 271 ms (254–277) | 93 ms (90–108) |
| 1000 steps, HTTP tools | 25 s (25–26) | 24 s (23–26) | 77 s (76–77) |
| 100 steps, HTTP tools | 1,308 ms (1,292–1,358) | 1,396 ms (1,058–1,503) | 1,460 ms (1,395–1,501) |
| 10 steps, HTTP tools | 128 ms (115–153) | 152 ms (133–158) | 93 ms (90–108) |

- **Long runs with a tool worker are 2.4 times as fast as before, and about twice as fast as LangGraph's.** They were slower than LangGraph's.
- **Short runs with a tool worker did not change,** and still take almost three times as long as LangGraph's.
- **HTTP tools did not change.** The 10-step row looks slower, so that case alone was run again for 24 rounds, alternating the builds: a step takes 11.5 ms at the median in both, and a run 143 ms now against 142 before ([`http-before-after-24.json`](../bench/compare/results/http-before-after-24.json)).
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
  | `long` | the same with 100 steps, one run per round, and again with 1000 |
  | `fanout` | one reply asking for 5 calls of a tool that takes 500 ms, 5 runs |
  | `concurrency` | 50 runs of 10 steps at once |
  | `*-delay` | the same with the 1 s model |

- **Fairness:** same Postgres, same tool code, a fresh database and fresh processes for every cell, warm-up runs thrown away, the order of the setups rotated and reversed between rounds, 5 rounds (3 for the 1000-step runs), median with the min and max. Nothing is tuned on either side: LangGraph has the default connection pool (4) and Sinuelo its default pool (max(4, CPUs) = 4).
- **LangGraph setup:** a `StateGraph` over `MessagesState`, `ChatAnthropic` with `cache_control`, `ToolNode`, and `AsyncPostgresSaver` on a `psycopg` pool, as its documentation shows ([source](../bench/compare/setups/langgraph_pg.py)). The durability modes are those of `langgraph/types.py`: `sync` persists before the next step starts, `async` while the next step runs, `exit` only when the graph ends (not measured). LangGraph's `DeltaChannel`, which stores less for long threads, is in beta and not used.
- **Prompt caching:** all setups ask for it the way their library offers it. The model server simulates what a provider's cache would read and write, counting bytes of JSON as a stand-in for tokens, without minimum sizes or expiry. It is not a measurement of a real provider.

**Versions and machine:** Intel(R) Xeon(R) Processor @ 2.10GHz, 4 CPUs, Linux; Python 3.13.18; Node 22.24.0; go1.27.5; Postgres 16.16 (shared_buffers 128MB, fsync and synchronous_commit on). Packages, pinned in [`requirements.txt`](../bench/compare/requirements.txt): anthropic 2.24.0, langgraph 1.3.5, langgraph-checkpoint-postgres 3.3.0, langchain-anthropic 1.9.2, langchain-core 1.9.6, psycopg 3.3.10, psycopg-pool 3.3.4, httpx 0.29.0, pydantic 2.14.4. Commit measured: `f35282d`, `main` after PR #25 (version 0.2.0); the raw files say `a0c674c`, which adds only the TypeScript setup and documentation. The crash checks were run on an earlier build. The first comparison measured `c1b69da`.

## Results

The first six tables are one session; the 1000-step runs are another, right after it. Times in ms; the spread in parentheses is the min and max over the rounds.

### Current build

#### steps

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts | sinuelo-sdk-before | sinuelo-http-before |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| step p50 ms | 1.6 (1.4–1.7) | 8.1 (7.6–9.3) | 9.6 (9.3–11.5) | 23.7 (22.9–24.8) | 12.6 (10.7–12.7) | 24.2 (18.7–24.3) | 23.2 (23.1–25.5) | 10.2 (9.3–12.1) |
| step p95 ms | 2.1 (1.7–2.3) | 10.0 (9.3–11.6) | 11.9 (11.3–13.7) | 31.4 (29.7–32.6) | 17.0 (14.1–17.4) | 28.9 (24.7–31.7) | 28.7 (28.0–32.3) | 14.6 (12.9–16.6) |
| over plain p95 | 0.0 | 7.9 (7.3–9.4) | 9.7 (9.5–11.6) | 29.1 (27.9–30.5) | 14.9 (11.8–15.7) | 27.2 (22.4–29.6) | 27.0 (25.8–30.2) | 12.5 (11.2–14.5) |
| start→model p50 | 0.8 (0.8–1.0) | 4.6 (4.0–5.5) | 7.7 (7.0–8.7) | 15.6 (15.2–16.6) | 16.8 (16.0–17.5) | 16.7 (13.2–16.9) | 15.0 (13.4–15.9) | 14.1 (12.8–17.1) |
| run total p50 ms | 19 (17–21) | 93 (90–108) | 110 (106–132) | 271 (254–277) | 152 (133–158) | 268 (209–277) | 259 (256–286) | 128 (115–153) |
| last reply→result p50 | 0.5 (0.4–0.5) | 6.4 (5.7–8.8) | 4.3 (4.0–5.0) | 6.2 (6.0–6.6) | 6.2 (5.6–7.3) | 6.3 (5.1–6.5) | 5.9 (5.7–6.4) | 5.9 (4.9–6.1) |
| runs/s | 51.83 (47.72–58.62) | 10.70 (9.27–11.06) | 8.99 (7.54–9.25) | 3.77 (3.61–3.88) | 6.52 (6.30–7.60) | 3.68 (3.62–4.72) | 3.81 (3.50–3.92) | 7.83 (6.49–8.58) |
| DB rows/run | 0 | 89 | 89 | 138 | 88 | 138 | 138 | 88 |
| DB data B/run | 0 | 76,212 (76,164–76,214) | 76,215 (76,206–76,229) | 47,801 (47,790–47,807) | 39,551 (39,319–39,601) | 47,865 (47,683–47,885) | 47,756 (47,714–47,798) | 39,274 (39,055–39,503) |
| DB disk B/run | 0 | 127,795 (124,518–129,434) | 127,795 (126,157–130,253) | 117,965 (117,146–120,422) | 190,054 (190,054–190,874) | 119,603 (117,965–119,603) | 119,603 (118,784–120,422) | 190,054 (167,936–190,054) |
| sent to model B/run | 37,521 | 38,456 | 38,456 | 39,915 | 39,915 | 39,882 | 39,915 | 39,915 |
| cache write B/run | 5,045 | 5,215 | 5,215 | 5,085 | 5,085 | 5,084 | 5,085 | 5,085 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 | 0 | 0 |

#### long

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts | sinuelo-sdk-before | sinuelo-http-before |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| step p50 ms | 3.1 (2.9–3.4) | 13.1 (12.5–13.6) | 15.7 (14.0–16.3) | 24.0 (19.3–26.1) | 13.2 (9.8–13.7) | 21.1 (20.4–26.1) | 27.7 (24.9–32.9) | 12.2 (12.0–12.9) |
| step p95 ms | 4.8 (4.2–5.1) | 18.9 (18.0–19.5) | 21.0 (18.9–23.1) | 29.3 (24.6–31.8) | 17.0 (13.3–18.0) | 27.3 (26.6–33.8) | 35.3 (33.9–42.0) | 16.2 (14.9–16.7) |
| over plain p95 | 0.0 | 14.2 (13.2–14.7) | 15.9 (14.7–18.1) | 24.3 (20.4–27.0) | 12.2 (9.1–13.1) | 23.1 (21.5–29.0) | 30.6 (28.7–37.2) | 11.3 (10.6–11.7) |
| start→model p50 | 1.1 (0.9–1.2) | 7.3 (5.0–8.3) | 12.4 (9.9–16.1) | 23.0 (17.5–27.2) | 27.7 (18.4–28.5) | 28.8 (18.8–31.1) | 24.8 (21.6–25.6) | 23.3 (21.6–25.1) |
| run total p50 ms | 433 (412–488) | 1,460 (1,395–1,501) | 1,592 (1,446–1,710) | 2,503 (2,074–2,716) | 1,396 (1,058–1,503) | 2,240 (2,171–2,703) | 2,895 (2,661–3,451) | 1,308 (1,292–1,358) |
| last reply→result p50 | 0.7 (0.6–1.4) | 84.1 (29.7–98.6) | 7.9 (7.1–8.4) | 7.1 (5.2–9.0) | 6.8 (5.2–8.3) | 6.7 (6.2–8.0) | 7.0 (6.0–9.7) | 6.9 (4.7–7.4) |
| runs/s | 2.31 (2.05–2.43) | 0.69 (0.67–0.72) | 0.63 (0.58–0.69) | 0.40 (0.37–0.48) | 0.72 (0.67–0.95) | 0.45 (0.37–0.46) | 0.35 (0.29–0.38) | 0.76 (0.74–0.77) |
| DB rows/run | 0 | 809 | 809 | 1,308 | 808 | 1,308 | 1,308 | 808 |
| DB data B/run | 0 | 1,684,889 (1,683,643–1,687,240) | 1,684,800 (1,682,104–1,685,858) | 448,832 (448,272–448,888) | 365,814 (364,750–366,094) | 448,832 (448,832–448,888) | 448,832 (448,776–448,888) | 365,842 (365,646–366,094) |
| DB disk B/run | 0 | 2,252,800 (2,252,800–2,260,992) | 2,252,800 (2,244,608–2,269,184) | 1,146,880 (1,138,688–1,171,456) | 1,875,968 (1,867,776–1,875,968) | 1,146,880 (1,138,688–1,155,072) | 1,146,880 (1,138,688–1,155,072) | 1,875,968 |
| sent to model B/run | 2,588,042 | 2,673,892 | 2,673,892 | 2,742,131 | 2,742,131 | 2,741,828 | 2,742,131 | 2,742,131 |
| cache write B/run | 49,997 | 51,697 | 51,697 | 50,397 | 50,397 | 50,394 | 50,397 | 50,397 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 | 0 | 0 |
| steps 6–25 p50 ms | 2.0 (1.8–2.4) | 9.8 (9.1–10.1) | 11.6 (10.2–12.7) | 22.3 (16.5–27.1) | 12.9 (8.5–14.7) | 20.9 (19.2–27.2) | 24.7 (21.8–29.1) | 11.6 (11.0–12.1) |
| last 20 steps p50 ms | 4.0 (3.8–4.1) | 16.9 (16.4–17.3) | 19.8 (17.7–22.3) | 24.4 (21.2–26.6) | 13.3 (10.6–15.3) | 20.8 (18.8–27.6) | 31.1 (28.9–39.8) | 12.4 (12.3–14.3) |

#### fanout

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts |
|---|---:|---:|---:|---:|---:|---:|
| step p50 ms | 503.9 (503.6–504.1) | 512.9 (511.5–514.3) | 514.6 (513.7–515.0) | 555.5 (537.5–556.6) | 522.2 (516.0–522.5) | 543.1 (536.0–559.0) |
| step p95 ms | 504.4 (503.9–507.8) | 513.7 (513.4–514.7) | 515.7 (514.7–517.7) | 562.2 (541.4–565.3) | 525.4 (518.6–526.9) | 554.2 (543.6–569.0) |
| over plain p95 | 0.0 | 9.5 (5.9–10.3) | 10.8 (7.9–12.4) | 57.4 (37.6–60.1) | 21.5 (14.8–22.2) | 46.4 (39.7–64.6) |
| start→model p50 | 1.2 (1.1–1.3) | 5.6 (4.7–6.3) | 9.1 (8.2–9.6) | 17.5 (10.6–17.9) | 16.5 (11.2–19.3) | 16.7 (12.9–18.6) |
| run total p50 ms | 507 (506–507) | 524 (522–527) | 530 (527–530) | 579 (553–579) | 545 (534–548) | 565 (554–585) |
| last reply→result p50 | 1.2 (0.8–1.2) | 6.0 (5.6–6.2) | 4.8 (4.4–5.1) | 6.8 (4.6–7.3) | 6.6 (5.2–7.6) | 6.2 (4.9–7.2) |
| runs/s | 1.97 (1.97–1.98) | 1.91 (1.90–1.91) | 1.89 (1.89–1.90) | 1.72 (1.72–1.80) | 1.83 (1.82–1.87) | 1.74 (1.70–1.79) |
| DB rows/run | 0 | 17 | 17 | 45 | 32 | 45 |
| DB data B/run | 0 | 13,613 (13,604–13,622) | 13,617 (13,607–13,623) | 17,045 (16,972–17,053) | 14,263 (14,209–14,283) | 17,041 (17,030–17,063) |
| DB disk B/run | 0 | 63,898 | 63,898 (63,898–65,536) | 121,242 (119,603–122,880) | 106,496 | 121,242 (119,603–122,880) |
| sent to model B/run | 4,084 | 4,169 | 4,169 | 4,344 | 4,344 | 4,338 |
| cache write B/run | 2,571 | 2,656 | 2,656 | 2,591 | 2,591 | 2,591 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 |

#### concurrency

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts |
|---|---:|---:|---:|---:|---:|---:|
| step p50 ms | 70.9 (63.6–75.8) | 310.7 (273.9–345.8) | 464.0 (408.2–521.1) | 51.7 (46.6–54.2) | 143.6 (126.5–154.2) | 51.2 (43.9–52.1) |
| step p95 ms | 84.3 (77.0–90.2) | 563.9 (477.0–657.9) | 534.7 (444.0–571.9) | 94.5 (83.0–96.3) | 181.8 (179.7–190.3) | 82.1 (69.1–100.7) |
| over plain p95 | 0.0 | 476.1 (398.8–571.8) | 455.0 (365.8–487.6) | 7.6 (-1.0–17.5) | 102.4 (92.8–104.8) | -2.2 (-16.7–16.4) |
| start→model p50 | 44.9 (40.1–57.4) | 102.4 (95.8–127.7) | 227.1 (192.2–244.4) | 1,238.9 (1,033.0–1,288.4) | 353.9 (328.9–406.4) | 1,287.6 (1,139.5–1,436.3) |
| run total p50 ms | 754 (746–836) | 5,001 (4,338–5,477) | 5,187 (4,413–5,642) | 1,768 (1,535–1,879) | 1,902 (1,749–1,965) | 1,809 (1,554–1,953) |
| last reply→result p50 | 12.2 (11.9–15.3) | 1,563.1 (1,292.8–1,644.3) | 219.8 (178.8–227.0) | 12.0 (11.0–13.0) | 34.6 (30.9–37.3) | 11.7 (9.6–12.3) |
| runs/s | 63.36 (57.19–64.56) | 9.93 (9.06–11.45) | 9.56 (8.79–11.24) | 17.42 (16.62–19.77) | 23.58 (22.84–25.44) | 16.36 (15.23–19.20) |
| DB rows/run | 0 | 89 | 89 | 138 | 88 | 138 |
| DB data B/run | 0 | 76,349 (76,343–76,374) | 76,365 (76,332–76,381) | 47,660 (47,578–47,678) | 39,205 (39,170–39,246) | 47,665 (47,626–47,718) |
| DB disk B/run | 0 | 105,185 (104,694–105,349) | 104,694 (104,202–105,349) | 88,146 (87,491–89,129) | 102,072 (101,745–103,055) | 88,146 (86,344–88,310) |
| sent to model B/run | 37,521 | 38,456 | 38,456 | 39,915 | 39,915 | 39,882 |
| cache write B/run | 4,985 | 5,155 | 5,155 | 5,025 | 5,025 | 5,025 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 |

#### steps-delay

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts |
|---|---:|---:|---:|---:|---:|---:|
| step p50 ms | 3.4 (3.0–3.6) | 10.0 (9.6–10.2) | 13.1 (12.2–13.9) | 27.2 (22.9–30.7) | 14.6 (11.9–15.7) | 27.8 (22.6–28.7) |
| step p95 ms | 3.9 (3.6–8.4) | 11.5 (11.1–12.8) | 14.8 (14.3–15.5) | 35.5 (28.1–42.0) | 19.1 (16.2–20.8) | 32.7 (28.1–37.6) |
| over plain p95 | 0.0 | 7.5 (3.2–8.8) | 11.1 (6.2–11.6) | 31.6 (24.2–38.2) | 15.2 (8.7–17.1) | 27.5 (24.2–33.8) |
| start→model p50 | 1.3 (1.3–1.7) | 6.1 (5.5–7.2) | 10.4 (9.5–11.1) | 21.0 (14.9–22.3) | 21.6 (15.5–24.7) | 22.4 (19.7–23.2) |
| run total p50 ms | 11,139 (10,712–11,344) | 11,213 (10,782–11,421) | 11,257 (10,818–11,458) | 11,451 (10,978–11,626) | 11,293 (10,846–11,494) | 11,425 (10,986–11,585) |
| last reply→result p50 | 1.4 (1.3–1.7) | 6.2 (6.0–6.7) | 6.7 (5.7–7.2) | 8.1 (7.2–8.8) | 8.2 (7.2–10.2) | 8.4 (7.8–9.5) |
| runs/s | 0.09 | 0.09 | 0.09 | 0.09 | 0.09 | 0.09 |
| DB rows/run | 0 | 89 | 89 | 138 | 88 | 138 |
| DB data B/run | 0 | 76,408 (76,350–76,468) | 76,400 (76,348–76,436) | 47,920 | 39,740 | 47,920 |
| DB disk B/run | 0 | 221,184 (217,088–221,184) | 221,184 (217,088–225,280) | 299,008 (294,912–303,104) | 335,872 (327,680–335,872) | 290,816 (286,720–307,200) |
| sent to model B/run | 37,554 | 38,489 | 38,489 | 39,948 | 39,948 | 39,915 |
| cache write B/run | 5,346 | 5,516 | 5,516 | 5,386 | 5,386 | 5,384 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 |

#### concurrency-delay

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts |
|---|---:|---:|---:|---:|---:|---:|
| step p50 ms | 3.2 (2.9–3.5) | 13.6 (12.5–16.5) | 17.1 (16.3–20.7) | 23.9 (19.7–24.5) | 12.4 (10.1–14.2) | 22.5 (20.4–25.7) |
| step p95 ms | 5.5 (4.7–6.1) | 44.8 (37.2–65.1) | 58.3 (43.2–82.8) | 33.0 (26.3–55.1) | 18.4 (13.3–19.4) | 32.4 (29.1–34.5) |
| over plain p95 | 0.0 | 40.1 (32.4–59.5) | 53.4 (37.6–77.2) | 27.4 (21.5–50.3) | 12.8 (8.5–14.6) | 27.7 (23.5–28.3) |
| start→model p50 | 23.9 (19.9–40.9) | 120.3 (113.1–153.2) | 197.8 (178.0–205.5) | 153.4 (140.4–162.9) | 158.5 (155.1–211.7) | 142.4 (128.2–166.6) |
| run total p50 ms | 11,118 (11,013–11,177) | 11,369 (11,347–11,410) | 11,529 (11,416–11,577) | 11,400 (11,358–11,537) | 11,312 (11,247–11,440) | 11,407 (11,328–11,507) |
| last reply→result p50 | 1.4 (1.3–1.5) | 6.7 (6.3–6.9) | 6.6 (6.3–6.9) | 7.2 (6.3–7.9) | 6.4 (5.7–7.9) | 6.6 (6.6–7.2) |
| runs/s | 4.22 (4.16–4.31) | 4.11 (4.09–4.22) | 4.08 (4.04–4.18) | 4.09 (4.05–4.19) | 4.11 (4.07–4.20) | 4.08 (4.07–4.19) |
| DB rows/run | 0 | 89 | 89 | 138 | 88 | 138 |
| DB data B/run | 0 | 76,401 (76,401–76,416) | 76,410 (76,400–76,465) | 47,920 | 39,740 | 47,920 |
| DB disk B/run | 0 | 105,185 (104,858–105,841) | 105,513 (105,021–105,841) | 90,276 (88,146–92,406) | 119,439 (104,038–120,259) | 91,095 (89,293–91,587) |
| sent to model B/run | 37,554 | 38,489 | 38,489 | 39,948 | 39,948 | 39,915 |
| cache write B/run | 4,988 | 5,158 | 5,158 | 5,028 | 5,028 | 5,028 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 |

### Runs of 1000 steps

One run per setup and round, 3 rounds.

#### long

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http | sinuelo-ts | sinuelo-sdk-before | sinuelo-http-before |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| step p50 ms | 16.7 (15.9–16.8) | 47.3 (45.9–49.1) | 71.6 (70.1–75.9) | 34.7 (33.4–39.0) | 20.8 (20.0–22.2) | 37.6 (36.4–38.9) | 93.0 (92.1–98.6) | 21.4 (21.3–22.3) |
| step p95 ms | 33.4 (30.4–35.6) | 91.7 (89.3–92.5) | 135.7 (132.2–145.2) | 51.8 (48.9–58.9) | 31.6 (26.7–32.7) | 50.9 (47.8–51.9) | 147.0 (143.7–155.6) | 30.8 (30.5–31.7) |
| over plain p95 | 0.0 | 58.3 (56.9–58.9) | 100.0 (98.7–114.8) | 18.5 (18.4–23.3) | -1.9 (-8.9–2.3) | 18.5 (12.2–20.6) | 113.3 (111.3–122.2) | -2.6 (-3.9–0.2) |
| start→model p50 | 1.4 (1.0–3.4) | 7.0 (6.5–8.6) | 11.0 (10.5–11.0) | 24.6 (21.8–27.0) | 26.0 (25.0–26.4) | 26.9 (23.3–27.9) | 23.7 (21.0–28.1) | 26.4 (23.2–26.9) |
| run total p50 ms | 19,837 (19,545–21,445) | 76,572 (75,500–77,138) | 80,827 (77,897–82,770) | 39,228 (39,106–41,163) | 24,349 (22,779–26,260) | 41,712 (39,663–42,100) | 94,502 (93,229–98,807) | 25,074 (24,852–26,078) |
| last reply→result p50 | 4.1 (3.6–4.2) | 20,431.7 (19,423.7–21,108.3) | 43.0 (34.3–43.5) | 9.6 (7.4–10.5) | 8.7 (8.0–10.0) | 10.8 (8.0–11.8) | 8.7 (6.9–11.2) | 9.0 (7.4–11.5) |
| runs/s | 0.05 | 0.01 | 0.01 | 0.03 (0.02–0.03) | 0.04 | 0.02 (0.02–0.03) | 0.01 | 0.04 |
| DB rows/run | 0 | 8,009 | 8,009 | 13,008 | 8,008 | 13,008 | 13,008 | 8,008 |
| DB data B/run | 0 | 114,544,436 (114,445,944–114,548,920) | 114,689,102 (114,643,110–114,693,116) | 4,499,717 (4,499,549–4,499,829) | 3,663,619 (3,663,451–3,663,731) | 4,499,829 | 4,499,829 (4,499,773–4,499,829) | 3,663,619 (3,663,507–3,663,675) |
| DB disk B/run | 0 | 121,454,592 (121,372,672–121,479,168) | 121,544,704 (121,503,744–121,569,280) | 7,602,176 (7,561,216–7,651,328) | 13,230,080 (10,993,664–13,647,872) | 7,634,944 (7,536,640–7,634,944) | 7,421,952 (7,421,952–7,446,528) | 14,229,504 (13,246,464–14,434,304) |
| sent to model B/run | 249,792,943 | 258,301,443 | 258,301,443 | 264,383,482 | 264,383,482 | 264,380,479 | 264,383,482 | 264,383,482 |
| cache write B/run | 496,398 | 513,398 | 513,398 | 500,398 | 500,398 | 500,395 | 500,398 | 500,398 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 | 0 | 0 | 0 |
| steps 6–25 p50 ms | 2.0 (1.8–2.5) | 9.8 (9.1–10.5) | 11.8 (11.7–13.9) | 24.0 (22.7–30.6) | 12.4 (11.6–14.4) | 24.0 (23.7–25.8) | 27.6 (24.8–28.5) | 13.6 (12.7–14.0) |
| last 20 steps p50 ms | 29.1 (28.3–34.2) | 78.7 (76.9–85.6) | 127.2 (124.9–154.0) | 48.2 (46.4–48.7) | 29.2 (23.5–30.2) | 50.8 (42.6–50.9) | 147.6 (136.8–157.5) | 29.3 (28.4–30.1) |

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
| Overhead per step at low load, p95 ≤ 50 ms | 14.9 ms (HTTP tools), 29.1 ms (Python worker), 27.2 ms (TypeScript worker) over the plain loop | **met** |
| Step 1000 against step 10, p50 ≤ 1.5× | HTTP tools: 12.4 → 29.2 ms (2.4×). These times include building and sending a request that grows with the run, which takes the plain loop from 2.0 to 29 ms. The runtime alone met the target at the median in [`benchmark.md`](benchmark.md#long-runs). Python worker: 24.0 → 48.2 ms (2.0×; 5.3× before), TypeScript: 24.0 → 50.8 ms (2.1×) | **not settled here** |
| Time to first token added, p95 ≤ 100 ms | not compared here. Measured alone: met one run at a time, not always with 20 or 50 at once ([`decisions.md`](decisions.md#token-streaming)) | **not measured here** |
| N parallel tool calls: the slowest plus the overhead | 5 × 500 ms take 522 ms (HTTP), 556 ms (Python worker), 543 ms (TypeScript) | **met** up to `max_parallel_tools` (10) |
| Input tokens at full price no more than a direct loop with caching | none outside a cache breakpoint; cache writes within 1% of the plain loop in the simulation | **met in simulation**; not checked with a provider, and string results cost a little more (above) |

## Limits

- One machine with 4 CPUs. Its speed differs between sessions: the same LangGraph scenario was up to 25% slower in the second session than in the first. That is why numbers from different sessions are compared only next to LangGraph's, and an old build is measured again in the session of the new one (`--before-bin`). The load average before each cell is in the raw files.
- One Python client process drives each setup. LangGraph and the plain loop execute the agent in that process, so at 50 runs at once they share one CPU core; Sinuelo's worker is a separate Go process. A deployment with several application processes would change the concurrency figures for all.
- Postgres is local, with default settings. A remote database adds a round trip to every write, and the setups make different numbers of them; not measured.
- The fake model answers with the whole reply at once, also when Sinuelo asks it to stream. Reading a real stream costs the worker about 65 µs of CPU per piece of text ([`decisions.md`](decisions.md#token-streaming)), which is not in these numbers. It returns tiny usage numbers and never fails. Rate limits and retries are not measured.
- Request bytes and the cache simulation stand in for tokens and billing; neither was checked against a real provider.
- Database size: *data* is the sum of the stored column values of live rows; *disk* includes indexes, TOAST and dead rows, and at a few runs is coarse (pages of 8 KB).

## Reproducing

Needs Go, Python 3.11+, Node 20+ and a Postgres whose user may create databases. See [`bench/compare/README.md`](../bench/compare/README.md).

```sh
./bench/compare/run.sh --quick                                          # about a minute
./bench/compare/run.sh --long-steps 100 --rounds 5                      # every scenario, about 30 minutes
./bench/compare/run.sh --scenarios long --long-steps 1000               # 1000 steps, about 15 minutes
./bench/compare/run.sh crash
python3 bench/compare/compare.py --report bench/compare/results/full-after-24.json  # needs the virtualenv
```

Raw results are in [`bench/compare/results`](../bench/compare/results), each with its commit and machine: `full-after-24.json` and `long-1000-after-24.json` are the tables above, and `crash.json` the crash checks. `full-after-21.json` and `long-1000-after-21.json` are the second comparison. The others are the first comparison: `full-after-13.json` (default settings), `slow-model-10.json` and `slow-model-100.json` (1 s model with 10 and 100 runs per worker), `concurrency-100.json`, `full-before-13.json` and `long-1000.json`.

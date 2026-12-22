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

Short version, current build, tools behind HTTP unless said otherwise. Sinuelo, like LangGraph, is slower than a plain loop in every timing of a single run. Against LangGraph it wins some cases and loses others.

**Where Sinuelo loses**

| Case | Sinuelo | LangGraph (async / sync) | Cause |
|---|---|---|---|
| 50 runs at once with a 1 s model, default settings | 0.86 runs/s (tool worker: 0.81) | 4.13 runs/s, async only | A worker runs 10 runs at a time by default ([`worker.go:41`](../internal/worker/worker.go)), and a run keeps its slot while the model answers. 550 model-seconds over 10 slots is 55 s. With `SINUELO_WORKER_CONCURRENCY=100`: 3.92 (worker: 3.88) against 4.15 |
| Step with tools in the Python worker, p50 | 16.8 ms | 6.7 / 7.4 ms | The run is handed over twice per call: task to the tool worker, result back, run claimed again |
| Step ~1000 of a run, tools in the Python worker (before PR #13, one run) | 127 ms (20 ms at the start) | 85 ms (10 ms), async only | The whole journal is replayed twice per tool call: when the result arrives ([`tasks.go:253`](../internal/store/tasks.go)) and when the run is claimed again ([`leases.go:60`](../internal/store/leases.go)). About 37 ms each with 5,000 events, measured with temporary timing logs |
| A 10-step run, start to result | 126 ms (worker: 208) | 79 / 87 ms | Start goes over HTTP and through the queue; `wait()` asks for the status from 50 ms on ([`client.py`](../sdk/python/src/sinuelo/client.py)) |
| Start request to first model call, p50 | 11 ms (worker: 12) | 4 / 6 ms | HTTP calls to register the agent and create the run, then a claim |
| 5 tool calls of 500 ms in one reply, step p50 | 516 ms (worker: 538) | 511 / 512 ms | Each call is its own journaled step |
| Bytes sent to the model | 6% above the plain loop | 2.5% above | Mostly JSON wrapping. A string result is also sent JSON-encoded, with quotes and escapes ([`llm.go:374`](../internal/agent/llm.go)): text with many newlines or quotes costs more input tokens than in the other setups |

What we are changing about each of these is on the [roadmap](roadmap.md#closing-the-gaps-the-comparison-found).

**Where Sinuelo does better**

| Case | Sinuelo | LangGraph (async / sync) |
|---|---|---|
| 50 runs at once, instant model, runs/s | 26.5 (worker: 17.7) | 13.3 / 12.3 |
| A 100-step run, start to result | 1,027 ms (worker: 2,170, which is worse) | 1,189 / 1,279 ms |
| Data stored for a 100-step run | 364 KB (worker: 447 KB) | 1.7 MB |
| Data stored for a 1000-step run | 3.7 MB (worker: 4.5 MB) | 115 MB, async only |
| After `kill -9` | finishes on its own about 35 s later | waits for the application to call it again |

**About the same:** the overhead of one step with HTTP tools at low load (p95 7.2 ms over the plain loop; LangGraph 6.1 / 7.2 ms).

## Method

- **Model:** one local server speaking the Anthropic Messages API. Each reply depends only on the conversation. No provider is called. It waits 0 ms, to expose the overhead, or about 1 s (±20%, the same for every setup).
- **Timing:** the model server records when each request arrives and each reply leaves, so all setups are timed by one clock from outside. A *step* here is the time from a reply leaving to the next request arriving: parsing it, running the tool, persisting, and building the next request. *Over plain* subtracts the plain loop's figure of the same round.
- **Agent:** one system prompt, two tools (the same Python functions everywhere; they return about 250 bytes), one tool call per model reply.

  | Scenario | What runs |
  |---|---|
  | `steps` | 10 tool calls (11 model calls), 10 runs one after the other |
  | `long` | the same with 100 steps in the main table (200 and 1000 in the earlier ones), one run per round |
  | `fanout` | one reply asking for 5 calls of a tool that takes 500 ms, 5 runs |
  | `concurrency` | 50 runs of 10 steps at once |
  | `*-delay` | the same with the 1 s model |

- **Fairness:** same Postgres, same tool code, a fresh database and fresh processes for every cell, warm-up runs thrown away, the order of the setups rotated and reversed between rounds, 3 rounds, median with the min and max. Nothing is tuned on either side: LangGraph has the default connection pool (4) and Sinuelo its default pool (max(4, CPUs) = 4).
- **LangGraph setup:** a `StateGraph` over `MessagesState`, `ChatAnthropic` with `cache_control`, `ToolNode`, and `AsyncPostgresSaver` on a `psycopg` pool, as its documentation shows ([source](../bench/compare/setups/langgraph_pg.py)). The durability modes are those of `langgraph/types.py`: `sync` persists before the next step starts, `async` while the next step runs, `exit` only when the graph ends (not measured). LangGraph's `DeltaChannel`, which stores less for long threads, is in beta and not used.
- **Prompt caching:** all setups ask for it the way their library offers it. The model server simulates what a provider's cache would read and write, counting bytes of JSON as a stand-in for tokens, without minimum sizes or expiry. It is not a measurement of a real provider.

**Versions and machine:** Intel(R) Xeon(R) Processor @ 2.10GHz, 4 CPUs, Linux; Python 3.13.18; go1.27.5; Postgres 16.16 (shared_buffers 128MB, fsync and synchronous_commit on). Packages, pinned in [`requirements.txt`](../bench/compare/requirements.txt): anthropic 2.24.0, langgraph 1.3.5, langgraph-checkpoint-postgres 3.3.0, langchain-anthropic 1.9.2, langchain-core 1.9.6, psycopg 3.3.10, psycopg-pool 3.3.4, httpx 0.29.0, pydantic 2.14.4. Commits measured: current build `c1b69da` (includes PR #13); concurrency-100 `c1b69da`; slow-model-10 and slow-model-100, the same binary (their files name a later commit that changes only documents); before PR #13 `18031c7`; 1000 steps `18031c7`.

## Results

Each table comes from one build and one session; do not compare numbers across tables as if they were one measurement. Times in ms; the spread in parentheses is the min and max over 3 rounds.

### Current build

#### steps

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 1.9 (1.3–1.9) | 6.7 (6.4–7.6) | 7.4 (6.9–7.7) | 16.8 (14.8–17.1) | 7.8 (6.6–7.9) |
| step p95 ms | 2.1 (1.6–2.9) | 9.0 (7.7–9.2) | 10.1 (8.3–10.5) | 19.8 (18.9–20.6) | 9.4 (9.0–10.0) |
| over plain p95 | 0.0 | 6.1 (6.1–7.0) | 7.2 (6.6–8.4) | 17.7 (17.3–17.7) | 7.2 (7.1–7.3) |
| start→model p50 | 1.0 (0.8–1.1) | 3.5 (3.2–3.8) | 5.7 (4.9–5.8) | 11.9 (10.8–12.0) | 10.8 (10.0–12.7) |
| run total p50 ms | 21 (15–23) | 79 (75–87) | 87 (78–88) | 208 (207–208) | 126 (125–127) |
| last reply→result p50 | 0.6 (0.4–0.6) | 4.5 (4.2–4.9) | 3.3 (2.9–3.5) | 23.0 (22.3–41.3) | 34.0 (33.9–44.4) |
| runs/s | 46.55 (45.91–62.80) | 12.91 (11.47–13.55) | 11.43 (11.28–12.57) | 4.81 (4.79–4.83) | 7.92 (7.86–8.00) |
| DB rows/run | 0 | 89 | 89 | 138 | 88 |
| DB data B/run | 0 | 76,201 (76,160–76,212) | 76,199 (76,183–76,206) | 47,171 (47,062–47,210) | 38,873 (38,854–38,924) |
| DB disk B/run | 0 | 125,338 (125,338–126,157) | 126,157 (124,518–126,157) | 117,146 (116,326–117,146) | 189,235 |
| sent to model B/run | 37,521 | 38,456 | 38,456 | 39,761 | 39,761 |
| cache write B/run | 5,045 | 5,215 | 5,215 | 5,085 | 5,085 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 |

#### long

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 2.6 (2.3–2.9) | 10.3 (10.3–10.4) | 12.6 (11.0–12.6) | 19.3 (18.9–19.8) | 8.1 (7.8–8.8) |
| step p95 ms | 4.4 (3.6–4.5) | 15.5 (14.1–16.4) | 17.3 (15.2–19.3) | 25.2 (24.5–25.3) | 10.2 (9.8–10.8) |
| over plain p95 | 0.0 | 11.9 (9.7–11.9) | 13.7 (10.8–14.8) | 20.9 (20.7–20.9) | 6.1 (5.8–6.3) |
| start→model p50 | 1.2 (0.9–1.4) | 4.5 (3.7–5.1) | 7.5 (6.3–7.5) | 14.6 (14.1–15.4) | 15.3 (12.8–15.7) |
| run total p50 ms | 378 (349–402) | 1,189 (1,111–1,214) | 1,279 (1,128–1,325) | 2,170 (2,169–2,173) | 1,027 (1,025–1,028) |
| last reply→result p50 | 0.6 (0.5–0.8) | 80.1 (58.9–132.3) | 5.1 (4.3–12.7) | 214.2 (153.6–218.1) | 179.4 (110.2–215.4) |
| runs/s | 2.65 (2.49–2.87) | 0.84 (0.82–0.90) | 0.78 (0.75–0.89) | 0.46 | 0.97 (0.97–0.98) |
| DB rows/run | 0 | 809 | 809 | 1,308 | 808 |
| DB data B/run | 0 | 1,681,104 (1,681,069–1,681,508) | 1,684,258 (1,682,172–1,684,593) | 447,012 (446,760–447,236) | 364,022 (363,658–364,050) |
| DB disk B/run | 0 | 2,244,608 | 2,260,992 (2,252,800–2,269,184) | 1,163,264 (1,155,072–1,171,456) | 1,867,776 |
| sent to model B/run | 2,588,042 | 2,673,892 | 2,673,892 | 2,740,717 | 2,740,717 |
| cache write B/run | 49,997 | 51,697 | 51,697 | 50,397 | 50,397 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 |
| steps 6–25 p50 ms | 2.0 (1.7–2.1) | 7.3 (6.0–7.7) | 8.1 (7.5–10.3) | 15.9 (14.9–16.0) | 6.6 (6.4–7.4) |
| last 20 steps p50 ms | 3.5 (3.4–3.8) | 14.5 (12.9–15.3) | 16.3 (14.3–17.5) | 21.6 (21.1–21.9) | 8.7 (8.2–8.7) |

#### fanout

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 503.5 (503.4–503.6) | 510.5 (510.2–512.1) | 511.8 (511.6–511.9) | 538.0 (535.3–539.5) | 515.7 (515.5–516.9) |
| step p95 ms | 503.8 (503.6–504.5) | 512.1 (511.4–512.5) | 512.8 (512.6–513.6) | 542.5 (541.6–563.4) | 517.7 (517.6–520.4) |
| over plain p95 | 0.0 | 8.0 (7.8–8.3) | 9.0 (9.0–9.1) | 38.0 (38.0–59.6) | 13.9 (13.0–16.7) |
| start→model p50 | 1.2 | 4.2 (3.9–4.7) | 6.4 (6.3–7.8) | 11.7 (11.6–13.0) | 13.5 (12.9–14.3) |
| run total p50 ms | 506 | 520 (519–523) | 523 (522–524) | 591 (590–593) | 593 (591–595) |
| last reply→result p50 | 0.9 (0.9–1.0) | 4.3 (3.7–5.1) | 3.6 (3.3–3.8) | 41.7 (38.2–43.1) | 62.9 (61.8–63.2) |
| runs/s | 1.98 | 1.93 (1.92–1.93) | 1.91 (1.91–1.92) | 1.69 | 1.69 (1.68–1.69) |
| DB rows/run | 0 | 17 | 17 | 45 | 32 |
| DB data B/run | 0 | 13,614 (13,609–13,622) | 13,612 (13,607–13,625) | 16,959 (16,959–16,985) | 14,198 (14,188–14,227) |
| DB disk B/run | 0 | 63,898 (63,898–65,536) | 63,898 (63,898–65,536) | 119,603 | 106,496 (106,496–108,134) |
| sent to model B/run | 4,084 | 4,169 | 4,169 | 4,316 | 4,316 |
| cache write B/run | 2,571 | 2,656 | 2,656 | 2,591 | 2,591 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 |

#### concurrency

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 59.6 (58.8–64.7) | 247.8 (242.2–266.6) | 363.3 (358.1–381.9) | 47.1 (46.1–53.0) | 28.4 (28.2–30.1) |
| step p95 ms | 66.9 (65.0–77.3) | 420.2 (411.8–529.0) | 415.7 (413.8–419.3) | 93.5 (85.7–96.5) | 35.3 (34.7–39.8) |
| over plain p95 | 0.0 | 355.2 (334.5–462.1) | 346.9 (338.4–354.4) | 18.8 (16.3–31.5) | -31.6 (-37.4–-30.3) |
| start→model p50 | 36.8 (32.9–38.4) | 89.6 (82.9–103.4) | 188.2 (179.5–201.0) | 1,019.2 (832.4–1,077.6) | 729.5 (721.3–809.8) |
| run total p50 ms | 653 (637–719) | 3,741 (3,701–4,135) | 4,039 (3,930–4,133) | 1,639 (1,625–1,784) | 1,161 (1,072–1,242) |
| last reply→result p50 | 11.5 (9.4–13.6) | 1,073.2 (957.3–1,203.7) | 180.0 (173.9–182.4) | 147.7 (141.8–156.0) | 129.0 (102.9–135.4) |
| runs/s | 73.22 (66.34–75.50) | 13.27 (12.02–13.41) | 12.26 (12.00–12.63) | 17.72 (15.96–17.82) | 26.49 (23.89–27.41) |
| DB rows/run | 0 | 89 | 89 | 138 | 88 |
| DB data B/run | 0 | 76,357 (76,328–76,379) | 76,361 (76,339–76,407) | 47,536 (47,522–47,614) | 39,186 (39,185–39,217) |
| DB disk B/run | 0 | 105,185 (105,021–105,185) | 105,021 (104,530–105,185) | 89,620 (88,965–89,784) | 108,626 (107,971–109,937) |
| sent to model B/run | 37,521 | 38,456 | 38,456 | 39,761 | 39,761 |
| cache write B/run | 4,985 | 5,155 | 5,155 | 5,025 | 5,025 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 |

### Sinuelo with `SINUELO_WORKER_CONCURRENCY=100` (not the default)

Same build as above, its own session. With an instant model, more slots do not raise Sinuelo's throughput (compare with the plain loop and LangGraph of this table, not of the one above). The setting matters when runs wait on the model, as the next section shows.

#### concurrency

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 65.1 (62.6–71.8) | 289.2 (260.2–293.2) | 381.0 (367.1–435.9) | 51.7 (44.3–57.0) | 119.5 (111.7–125.5) |
| step p95 ms | 72.8 (72.1–89.1) | 462.9 (461.3–562.9) | 431.0 (413.1–611.9) | 94.3 (76.7–111.0) | 170.5 (138.5–234.0) |
| over plain p95 | 0.0 | 389.2 (373.8–490.1) | 341.9 (341.0–539.2) | 21.5 (4.6–21.8) | 81.4 (66.3–161.2) |
| start→model p50 | 38.7 (35.2–41.4) | 113.2 (93.0–114.9) | 210.7 (188.2–216.3) | 929.8 (917.8–1,036.5) | 340.0 (322.5–368.2) |
| run total p50 ms | 710 (682–774) | 4,568 (3,969–4,644) | 4,170 (4,060–4,936) | 1,793 (1,555–1,825) | 1,809 (1,709–1,873) |
| last reply→result p50 | 10.9 (9.7–13.2) | 1,315.8 (1,110.9–1,472.7) | 187.7 (176.3–191.9) | 134.8 (131.6–141.8) | 164.2 (152.9–250.7) |
| runs/s | 67.67 (62.43–70.76) | 10.88 (10.70–12.52) | 11.90 (10.06–12.22) | 17.38 (16.01–17.95) | 24.67 (21.95–25.92) |
| DB rows/run | 0 | 89 | 89 | 138 | 88 |
| DB data B/run | 0 | 76,361 (76,354–76,398) | 76,361 (76,360–76,371) | 47,561 (47,496–47,634) | 39,166 (39,160–39,222) |
| DB disk B/run | 0 | 105,185 (104,530–105,677) | 104,858 (104,202–105,021) | 89,129 (88,801–89,293) | 103,875 (103,711–104,202) |
| sent to model B/run | 37,521 | 38,456 | 38,456 | 39,761 | 39,761 |
| cache write B/run | 4,985 | 5,155 | 5,155 | 5,025 | 5,025 |
| uncached B/run | 0 | 0 | 0 | 0 | 0 |

### 50 runs at once with a 1 s model

The current build, in its own session, with the plain loop and `langgraph-sync` left out. A run holds its slot while it waits for the model, so the default of 10 runs per worker is the limit here, not the machine. More slots, or more workers, remove most of the difference.

#### 10 runs per worker (the default)

| | langgraph-async | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|
| step p50 ms | 10.8 (9.9–13.1) | 93.5 (92.9–96.7) | 9.8 (9.4–10.0) |
| step p95 ms | 36.5 (36.1–45.4) | 524.1 (445.5–530.4) | 13.1 (12.7–14.4) |
| start→model p50 | 131.4 (118.4–144.3) | 24,235.2 (23,636.9–24,480.6) | 22,175.7 (22,145.8–22,444.2) |
| run total p50 ms | 11,309 (11,269–11,317) | 37,212 (36,793–37,281) | 33,819 (33,778–33,891) |
| last reply→result p50 | 4.9 (4.7–6.0) | 494.7 (486.5–548.3) | 509.6 (496.6–651.6) |
| runs/s | 4.13 (4.11–4.17) | 0.81 | 0.86 |

#### 100 runs per worker

| | langgraph-async | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|
| step p50 ms | 11.2 (10.3–11.4) | 21.1 (21.1–21.5) | 10.1 (10.0–10.2) |
| step p95 ms | 32.5 (30.3–49.2) | 30.4 (27.8–33.4) | 14.2 (13.7–14.4) |
| start→model p50 | 114.3 (111.7–115.0) | 141.6 (136.8–186.3) | 171.2 (149.7–206.6) |
| run total p50 ms | 11,280 (11,221–11,320) | 11,738 (11,670–11,788) | 11,722 (11,721–11,792) |
| last reply→result p50 | 5.3 (5.3–5.8) | 472.9 (470.7–519.7) | 515.8 (509.3–523.3) |
| runs/s | 4.15 (4.10–4.17) | 3.88 (3.87–3.93) | 3.92 (3.87–3.92) |

### Before PR #13: with a 1 s model

Taken before `wait()` was changed to check from 50 ms on: it then slept 1 s between checks, which adds up to 1 s to Sinuelo's run totals here. Step times, database and request sizes do not depend on it. Fixed model waits are most of these runs, so they were not repeated.

#### steps-delay

| | plain | langgraph-async | langgraph-sync | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|---:|
| step p50 ms | 2.5 (2.3–2.7) | 6.5 (6.3–7.9) | 8.6 (8.3–9.3) | 15.0 (14.4–15.9) | 9.8 (7.7–12.2) |
| step p95 ms | 2.7 (2.5–3.7) | 8.0 (7.9–11.0) | 11.0 (10.1–11.6) | 20.5 (19.2–21.6) | 11.9 (10.9–13.9) |
| over plain p95 | 0.0 | 5.5 (5.2–7.4) | 8.2 (6.4–9.1) | 17.7 (15.6–19.1) | 9.2 (7.2–11.4) |
| start→model p50 | 1.0 (0.8–1.1) | 4.0 (3.8–4.5) | 5.5 (5.1–5.7) | 11.1 (10.0–11.9) | 12.5 (11.5–14.8) |
| run total p50 ms | 11,132 (10,689–11,274) | 11,193 (10,739–11,320) | 11,198 (10,771–11,343) | 12,051 (11,046–12,052) | 12,054 (11,051–12,059) |
| last reply→result p50 | 1.2 (0.9–1.2) | 4.5 (4.4–4.8) | 4.9 (4.3–5.0) | 632.6 (213.3–785.4) | 696.8 (254.4–861.0) |
| runs/s | 0.09 | 0.09 | 0.09 | 0.08 (0.08–0.09) | 0.08 (0.08–0.09) |

### Before PR #13: one run of 1000 steps

**One run per setup**, not a median over rounds; `langgraph-sync` was not included. Sinuelo's totals can include up to 1 s of `wait()` polling.

#### long

| | plain | langgraph-async | sinuelo-sdk | sinuelo-http |
|---|---:|---:|---:|---:|
| step p50 ms | 17.2 | 50.5 | 81.4 | 15.4 |
| step p95 ms | 40.6 | 92.4 | 136.9 | 24.2 |
| run total p50 ms | 22,539 | 77,666 | 84,322 | 19,084 |
| last reply→result p50 | 4.9 | 20,937.4 | 60.1 | 296.2 |
| DB rows/run | 0 | 8,009 | 13,008 | 8,008 |
| DB data B/run | 0 | 114,514,175 | 4,499,325 | 3,662,583 |
| DB disk B/run | 0 | 121,372,672 | 7,561,216 | 12,140,544 |
| steps 6–25 p50 ms | 2.0 | 10.0 | 19.9 | 8.4 |
| last 20 steps p50 ms | 43.3 | 85.3 | 126.9 | 25.0 |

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
- **LangGraph** runs inside the application, with no server to operate. It keeps a checkpoint per superstep, which allows resuming from, inspecting or forking an earlier point of a thread, and it has graphs, interrupts and token streaming, which this comparison does not exercise. Sinuelo had no token streaming when this was measured.
- **The plain loop** does none of this and is the fastest.

## Against the roadmap's budget

| Target | Result | |
|---|---|---|
| Overhead per step at low load, p95 ≤ 50 ms | 7.2 ms (HTTP tools), 17.7 ms (Python worker) over the plain loop | **met** |
| Step 1000 against step 10, p50 ≤ 1.5× | HTTP tools: 8.4 → 25 ms (3×). These times include building and sending a request that grows with the run, which takes the plain loop from 2 to 43 ms. The runtime alone met the target at the median in [`benchmark.md`](benchmark.md#long-runs). Python worker: 20 → 127 ms (6.4×) | **not met for worker tools; not settled here for HTTP tools** (one run) |
| Time to first token added, p95 ≤ 100 ms | no token streaming when this was measured. Added since; not compared here (see [`decisions.md`](decisions.md#token-streaming)) | **not measured here** |
| N parallel tool calls: the slowest plus the overhead | 5 × 500 ms take 516 ms (HTTP), 538 ms (worker) | **met** up to `max_parallel_tools` (10) |
| Input tokens at full price no more than a direct loop with caching | none outside a cache breakpoint; cache writes within 1% of the plain loop in the simulation | **met in simulation**; not checked with a provider, and string results cost a little more (above) |

## Limits

- One machine with 4 CPUs, shared with other work for part of the earlier sessions. The load average before each cell is in the raw files. The container restarted between the earlier sessions and the last one, after which it reports a different CPU clock (2.10 GHz, 2.30 before) and a repeat of one scenario differed by 20–40%. That is why tables are not mixed.
- One Python client process drives each setup. LangGraph and the plain loop execute the agent in that process, so at 50 runs at once they share one CPU core; Sinuelo's worker is a separate Go process. A deployment with several application processes would change the concurrency figures for all.
- Postgres is local, with default settings. A remote database adds a round trip to every write, and the setups make different numbers of them; not measured.
- The fake model streams nothing, returns tiny usage numbers and never fails. Rate limits and retries are not measured.
- Request bytes and the cache simulation stand in for tokens and billing; neither was checked against a real provider.
- Database size: *data* is the sum of the stored column values of live rows; *disk* includes indexes, TOAST and dead rows, and at a few runs is coarse (pages of 8 KB).

## Reproducing

Needs Go, Python 3.11+ and a Postgres whose user may create databases. See [`bench/compare/README.md`](../bench/compare/README.md).

```sh
./bench/compare/run.sh --quick                                          # about a minute
./bench/compare/run.sh --scenarios steps,long,fanout,concurrency --long-steps 100   # current-build table
./bench/compare/run.sh --scenarios steps-delay,concurrency-delay        # 1 s model
SINUELO_WORKER_CONCURRENCY=100 ./bench/compare/run.sh --scenarios concurrency-delay
./bench/compare/run.sh --scenarios long --long-steps 1000 --rounds 1    # 1000 steps
SINUELO_WORKER_CONCURRENCY=100 ./bench/compare/run.sh --scenarios concurrency
./bench/compare/run.sh crash
python3 bench/compare/compare.py --report bench/compare/results/full-after-13.json  # needs the virtualenv
```

Raw results are in [`bench/compare/results`](../bench/compare/results): `full-after-13.json`, `concurrency-100.json`, `slow-model-10.json`, `slow-model-100.json`, `full-before-13.json` (all scenarios, 200-step `long`), `long-1000.json` and `crash.json`, each with its commit and machine.

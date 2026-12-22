# Benchmark

What the runtime itself costs: the API server and Go workers run as separate processes against Postgres, the model is `fake:echo` or a script, and tools do no work. Latencies come from the timestamps the runtime writes (`runs`, `steps`, `approvals`).

```sh
make bench          # full matrix (≈10 min); JSON in bin/benchmark.json
go run ./cmd/bench -bin bin/sinuelo -scenarios long   # not in the default matrix; see "Long runs"
make bench-quick    # steps, 4 workers, 200 runs; fails on a >35% drop in steps/s against docs/benchmark.json (the case varies ≈20% between rounds)
go run ./cmd/bench -h
```

| Scenario | Each run |
|---|---|
| `steps` | 5 model steps, no tools: overhead per step |
| `tools` | model → tool → model → tool → model; the tool runs in an SDK-style worker over `/v1/tasks/poll` |
| `approval` | model → approval → tool → model; the bench approves as soon as the approval appears |
| `idle` | one 1-step run every 1.5 s, one worker: latency with no load |

Runs are created by 16 concurrent clients, all at once: the numbers at 1000 runs are a burst, so queue time dominates `total` there. Each process ran with `SINUELO_DB_MAX_CONNS=5` (see finding 1).

This page compares Sinuelo with itself, commit by commit. For the same agent on a plain loop and on LangGraph, see [comparison.md](comparison.md).

## Results

2026-12-11 · Windows 11, 16 CPUs · Go 1.27.4 · Postgres 17.12 in Docker (default settings, `max_connections=100`) · this branch: findings 1, 2 and 4 fixed, finding 3 not applied. Raw numbers: [`benchmark.json`](benchmark.json). The numbers before the fixes are in the findings.

```
scenario  wkr  runs    runs/s  steps/s  queue p50/p99     step gap p50/p99  step p50/p99      total p50/p99      ev/run   B/run conns locks
steps       1   200      20.2    101.0  4843/9116         51.5/107          25.2/55.3         5437/9497            18.0    4456    12     1
steps       1  1000      20.4    101.9  23.6s/44.8s       51.1/98.2         25.3/49.8         24.1s/45.2s          18.0    4456    13     2
steps       4   200      40.6    202.9  1409/3109         97.5/187          47.9/113          2198/3744            18.0    4456    27     2
steps       4  1000      43.8    218.8  8098/16.0s        94.3/169          46.4/86.6         8877/16.6s           18.0    4456    27     5
steps      16   200       6.2     31.1  114/505           208/561           101/251           1993/30.6s           18.0    4456    86     6
steps      16  1000      52.3    261.6  108/213           197/343           98.4/192          1834/2635            18.0    4456    87    32
tools       1   200      16.7     83.6  5566/10.5s        73.8/326          22.6/236          6356/11.3s           24.0    5881    12     4
          task created → at a tool worker: 369/634 · poll with a task: 225/1489 · polls that waited for a free slot: 0%
tools       1  1000      16.7     83.3  28.1s/54.3s       70.4/333          23.7/244          28.7s/55.1s          24.0    5881    13    18
          task created → at a tool worker: -436.4/197 · poll with a task: 416/1906 · polls that waited for a free slot: 0%
tools       4   200      30.7    153.4  1764/2861         112/350           48.5/689          2933/3911            24.0    5881    28     4
          task created → at a tool worker: 218/563 · poll with a task: 113/1128 · polls that waited for a free slot: 3%
tools       4  1000      32.6    163.0  6910/12.2s        134/390           48.6/851          8227/12.9s           24.0    5882    28    36
          task created → at a tool worker: 28.5/568 · poll with a task: 217/872 · polls that waited for a free slot: 1%
tools      16   200       6.3     31.7  75.2/139          119/290           54.3/2128         3861/30.7s           24.0    5882    87    11
          task created → at a tool worker: 852/1718 · poll with a task: 437/3276 · polls that waited for a free slot: 11%
tools      16  1000      15.1     75.5  65.0/125          113/244           50.9/7328         10.1s/13.7s          24.0    5882    88    37
          task created → at a tool worker: 4527/7356 · poll with a task: 438/847 · polls that waited for a free slot: 13%
approval    1   200      19.4     58.1  3365/7302         126/658           18.2/248          3913/7805            20.0    4609    13     2
          approval decided → completed: 288/768
          task created → at a tool worker: 177/438 · poll with a task: 224/1639 · polls that waited for a free slot: 0%
approval    1  1000      20.9     62.6  21.6s/42.6s       126/355           18.7/231          22.0s/43.1s          20.0    4609    14    10
          approval decided → completed: 293/529
          task created → at a tool worker: 562/1243 · poll with a task: 218/1546 · polls that waited for a free slot: 0%
approval    4   200      37.2    111.6  190/1553          164/1320          38.6/798          1870/2615            20.0    4609    28     9
          approval decided → completed: 852/1292
          task created → at a tool worker: 215/521 · poll with a task: 369/1899 · polls that waited for a free slot: 6%
approval    4  1000      39.4    118.2  657/1254          271/1625          37.9/857          2525/3340            20.0    4609    28    23
          approval decided → completed: 872/1623
          task created → at a tool worker: -542.4/307 · poll with a task: 494/1624 · polls that waited for a free slot: 4%
approval   16   200      28.3     85.0  64.6/156          379/2334          45.1/1479         2600/3808            20.0    4609    87     5
          approval decided → completed: 1101/1853
          task created → at a tool worker: 461/939 · poll with a task: 836/1617 · polls that waited for a free slot: 9%
approval   16  1000      27.3     81.8  60.7/149          276/2759          45.0/1508         2794/4602            20.0    4609    89    32
          approval decided → completed: 1012/2419
          task created → at a tool worker: 448/1128 · poll with a task: 971/2023 · polls that waited for a free slot: 2%
idle        1    20       0.7      0.7  24.5/49.8         0.0/0.0           11.5/13.9         79.2/144              6.0    1348     8     0
```

Times in ms. *queue*: created → started. *step gap*: a step's end → the next step's start. *step*: a step's start → end (for tools, the full round trip through the tool worker). *conns*: most Postgres connections seen; *locks*: samples (every 250 ms) of sessions waiting on a lock. *task created → at a tool worker* compares this process's clock with Postgres's (in Docker); the offset is estimated and off by up to a few hundred ms under load, so small and negative values mean "about zero".

**Open:** in this run, `steps` and `tools` with 16 workers and 200 runs had ~11 runs each that sat for 30 s between `RUN_STARTED` and their first step, on 8 different workers, all created in the case's first 2 s. No lease was lost (no `RUN_RECOVERED`) and no error was logged. About 25 more runs of 16-worker cases, alone and in the same sequence as the matrix, did not reproduce it. In that window the worker does only three database calls (load the agent snapshot, rebuild the state, append `STEP_SCHEDULED`), so getting a connection is the main suspect, with Docker's port proxy on Windows a candidate; the cause is not known. The bench now counts runs that sit more than 5 s after `RUN_STARTED` and prints the case's log files (one per case and process, kept), so the next occurrence comes with evidence.

## What it shows

- **The ceiling is about 200–260 steps/s (40–52 runs/s of 5 steps).** Going from 4 to 16 workers adds little: a no-op step takes ≈100 ms instead of 25 ms, and lock waits rise. The limit is write contention in one Postgres (each step is a transaction: journal append and projection), not worker count. Postgres here runs in Docker on Windows with default settings, so treat the absolute numbers as a floor.
- **With no load, overhead is small:** a run is picked up 22 ms after creation (p50) and a one-step run finishes in 77 ms. `LISTEN/NOTIFY` wakes workers; polling is only a fallback.
- **Journal cost:** 18 events and ≈4.5 KB per 5-step run; ≈0.9 KB per step. At 100 runs/s of this shape that is ≈1.5 GB a day, which makes retention (roadmap, Phase 2) a real need.

## Findings

1. **The connection pool exhausted Postgres at 16 workers (fixed).** Each process opened up to `max(4, CPUs)` connections: 16 here, so 17 processes could open 272 against a limit of 100. Workers then failed with `too many clients`, and throughput fell to 2.8 runs/s with a p99 of 70 s. The URL parameter `pool_max_conns` did not help, because the commands also open plain connections that reject it. **Fix in this change:** `SINUELO_DB_MAX_CONNS` caps the pool per process (listed in `sinuelo help env`). **Still to do:** pick a default from the worker's concurrency instead of CPUs, and have `sinuelo doctor` warn when processes × pool size exceeds `max_connections`.

2. **The ~240 ms gap after tools is queueing, not latency.** Split by transition (tools, 2 workers, 50 runs): model → tool p50 43 ms, but **tool → model p50 321 ms**. With no queue (10 runs on 40 slots) the same transitions take 29 ms and 54 ms. The cause: when a tool completes, `RUN_RESUMED` sets `available_at = NOW()`, and claims are FIFO by `available_at`. A run coming back from a tool, an approval or a sleep goes to the **back** of the queue, behind every run created since. Under load, work already in progress waits behind new work. The approval cases show this most: from a decision to the end of a one-step remainder takes 2.4–28 s. **Fixed:** runs are now claimed by `created_at` (migration 5 adds the index), so a resumed run goes ahead of runs created after it. Interleaved A/B, 4 workers, median of 3 rounds each:

   | Case | Gap after a step, p50 | Run total, p50 | p99 | steps/s |
   |---|---|---|---|---|
   | tools, 200 runs | 435 → **116 ms** | 6.3 → **3.7 s** | 6.6 → 5.6 s | 118 → 139 |
   | tools, 1000 runs | 472 → **134 ms** | 23.3 → **16.1 s** | 24.4 → 23.9 s | 153 → 147 |
   | approval, 200 runs | 430 → 267 ms | 3.2 → 3.8 s | 3.9 → 4.4 s | 106 → 96 |
   | approval, 1000 runs | 728 → 270 ms | 12.1 → 12.5 s | 16.2 → 15.2 s | 109 → 105 |

   Throughput stays the same within the noise (the `steps` case, which this does not touch, varies ±20% between rounds), and work in progress finishes sooner. The approval cases do not improve end to end: after the decision their time goes to waiting for a tool-worker slot (finding 4), and tasks are still claimed FIFO.

3. **The tool long-poll checked every 200 ms** (`internal/api/phase4.go`), while run claims use `NOTIFY` **(fixed)**. A trigger on `tasks` (migration 6) sends `sinuelo_tasks_pending` with the task's tenant, agent and tool, and the API wakes the oldest waiting poll that serves them. A poll that got as many tasks as it asked for wakes the next poll of its tenant, and an unused wake-up is passed on. Polling every second stays as fallback (every 200 ms while the listener is down). The listener uses a connection of its own: a pooled one held forever made `Pool.Close` hang on shutdown.

   Waking one poll matters. A first version woke every waiting poll; with 32 tool workers that made a run at low load **52% slower** than plain polling (total p50 571 → 868 ms), as all polls hit Postgres at once. Three-way A/B, 4 Go workers, median of 3 rounds (2 for 32 tool workers):

   | Case | Polling (before) | `NOTIFY`, wake all | `NOTIFY`, wake one (this) |
   |---|---|---|---|
   | approval, 10 runs: task wait p50 | 120 ms | 46 ms | **56 ms** |
   | approval, 10 runs: decided → done p50 | 323 ms | 215 ms | **245 ms** |
   | tools, 1000 runs: run total p50 | 11.8 s | 7.6 s | **8.5 s** |
   | approval, 1000 runs: run total p50 | 3.0 s | 2.3 s | **2.3 s** |
   | 32 tool workers, tools, 10 runs: run total p50 | 571 ms | 868 ms | **590 ms** |
   | 32 tool workers, tools, 1000 runs: run total p50 | 5.9 s | 3.1 s | **3.4 s** |

   Throughput does not change. Lock-wait samples rise under load with both `NOTIFY` versions alike (e.g. 45 → 232/244 with 32 tool workers), so they follow the faster delivery of tasks (more tool results land at once), not the wake-ups. An earlier note here blamed them on waking every poll; the three-way run shows otherwise.

4. **Tool step p99 grows to 6–22 s at 1000 runs: tasks waited for tool workers that had room (fixed).** The step's clock starts when the task is created, so the wait counts as step time. Measuring it directly (task created → handed to a tool worker) showed that slots were never the limit: 0% of polls waited for a free slot, and a poll took 40–60 ms. But each poll returned **one** task, and a worker polls one at a time. That capped a tool worker at about 1 ÷ poll latency (≈20 tasks/s under load) however many slots it had, and tasks queued for 5–10 s.

   **Fix:** `POST /v1/tasks/poll` accepts `max_tasks`. The worker passes its free slots and gets up to that many tasks, claimed in one transaction; without it the response is unchanged. Both SDKs and the bench ask for their free slots. Interleaved A/B on the same server (bench `-batch=false|true`), 4 workers, median of 3 rounds:

   | Case | Task wait, p50 | Run total, p50 | p99 | Approval decided → done, p50 |
   |---|---|---|---|---|
   | tools, 200 runs | 958 → **≈90 ms** | 3.3 → **2.6 s** | 5.3 → 3.5 s | |
   | tools, 1000 runs | 5.2 s → **≈0** | 14.7 → **9.4 s** | 22.1 → 16.8 s | |
   | approval, 200 runs | 1.8 s → **≈290 ms** | 3.2 → **2.6 s** | 3.8 → 3.8 s | 2.1 → **1.0 s** |
   | approval, 1000 runs | 9.6 s → **≈0** | 11.9 → **2.7 s** | 13.9 → 4.1 s | 10.2 → **0.85 s** |
   | tools / approval, 10 runs | 65 / 126 → 57 / 100 ms | no change | | |

   Throughput (steps/s) does not change: the runtime was not the limit, the delivery of tasks was. A poll with a task takes longer (≈200–600 ms instead of 40–50 ms) because it claims many tasks in one transaction. Task wait compares this process's clock with Postgres's (in Docker); the offset is estimated from round trips and is off by up to ≈100 ms, which is why some medians come out slightly negative. Read the small values as "about zero".

   The step's clock still includes the wait for a tool worker; splitting "waiting for a tool worker" from "running" would make saturation visible on the run page and in `step_duration`.

## Long runs

`-scenarios long` runs one run of 1000 steps (`-long-steps`) on one worker and reports how long a step takes early and late, as the time between consecutive steps finishing. Variants (`-long-variants`): `tiny` and `4kb` (fake model, output size), `agent` (scripted model calling an HTTP tool that returns 4 KB) and `worker` (the same with an SDK-style tool worker).

2026-12-22 · Linux, 4 CPUs shared with other work · Go 1.27.5 · Postgres 16.16. Before is commit 5bd0353, where every append replayed the journal; the two builds were run interleaved. Medians (before: 4 rounds; after: 6; worker: 1 each), per step p50 in ms:

| Variant | Before: steps 2–50 → last 50 | ratio | After: steps 2–50 → last 50 | ratio (range) |
|---|---|---|---|---|
| tiny | 4.7 → 38 | ×8.8 | 2.8 → 3.4 | ×1.26 (0.78–1.73) |
| 4kb | 6.3 → 82 | ×12.5 | 3.6 → 2.9 | ×0.93 (0.54–1.11) |
| agent | 4.9 → 63 | ×13.3 | 3.1 → 3.9 | ×1.21 (1.03–1.95) |
| worker | 182 → 104 | ×0.57 | 186 → 162 | ×0.87 |

A 1000-step run went from 21–73 s to 3–5 s (tiny, 4kb, agent). At a few milliseconds a step, one round moves by a factor of two, so compare medians.

`worker` shows nothing either way: a step there is dominated by the wait for the tool worker, and its two "before" rounds gave ×0.57 (above) and ×1.14. Tool results, approvals and messages are written by others than the lease holder and still replay the whole journal, ≈20–30 ms for a 1000-step run.

## Parallel tool calls

`-scenarios fanout` runs a scripted model that asks for 5 tool calls in one reply (`-fanout-calls`), each taking 2 s (`-tool-delay`), then answers: HTTP tools, and tools on an SDK-style worker. One worker, 5 runs one after the other. `-fanout-max-parallel 1` keeps the calls in order.

2026-12-22 · Linux, 4 CPUs shared with other work · Go 1.27.5 · Postgres 16.16. Total run time p50:

| Case | Before (d9c679b) | `max_parallel_tools` 10 (default) | 1 |
|---|---|---|---|
| HTTP tools | 10.07 s, 24 events, 7.1 KB | **2.07 s**, 24 events, 7.1 KB | 10.1 s, 24 events, 7.1 KB |
| Tool workers | 11.08 s, 39 events, 9.0 KB | **2.25 s**, 32 events, 8.0 KB | 11.1 s, 44 events, 9.7 KB |

The other scenarios, 200 runs on 4 workers, three interleaved rounds against the same commit, show no difference above the noise in steps/s or latency. A call handed to a tool worker now writes one more event (`STEP_DISPATCHED`): `tools` goes from 24 to 26 events and 5.9 to 6.2 KB per run.

## Method notes

- Each case uses a new tenant and freshly started processes; the database (`sinuelo_bench`) is shared across cases and grows during the run.
- Tool workers and the approver run inside the bench process; they speak the same HTTP protocol as the SDKs.
- The approver polls the database every 20 ms, so up to 20 ms of each "decided → completed" figure is the bench's own delay.
- Numbers on another machine will differ. Compare commits on the same machine with `-baseline`.

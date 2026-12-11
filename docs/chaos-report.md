# Chaos report

The latest run of `make chaos` used these settings: 3 min, 150 runs, faults on 30% of calls, Postgres restarted every 45 s. It ran on 2026-12-11, on Windows 11, with Postgres 17 in Docker.

```
==== Sinuelo chaos report ====
runs:            150  map[COMPLETED:150]
kills:           map[server:4 toolworker:13 worker:34]  (postgres restarts: 3)
recoveries:      29 runs taken over after a crash
unknown steps:   29, reconciled: map[completed:29]
model faults:    map[ok:538 overloaded:114 rate_limited:115]
effects:         314 distinct, faults map[ambiguous_500:35 ambiguous_timeout:27 not_processed:70 ok:313]
violations:      0
```

How to read it:

- **kills:** processes ended with `TerminateProcess` (the equivalent of `kill -9`), with no shutdown.
- **recoveries:** runs that another worker took over after their owner died.
- **unknown steps:** non-idempotent calls whose outcome was uncertain: a worker died during the call, or a 500 or a timeout came after the effect. The runtime repeated none of them; the harness reconciled each one by checking the external system.
- **effects / faults:** `ambiguous_*` are failures that came **after** the effect happened, the most dangerous case for duplication.
- **violations: 0:** this means all of the following held:
  - the journal had no gaps and matched the projections;
  - no step completed twice;
  - no non-idempotent effect was duplicated;
  - leases and tasks were consistent;
  - every run finished.

To check that the checker catches real errors, `make chaos-sabotage` declares the non-idempotent tools as idempotent. In a 60 s run it reported 6 duplicated effects and exited with code 1.

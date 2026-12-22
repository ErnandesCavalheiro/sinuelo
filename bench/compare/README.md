# Comparison: the same agent on a plain loop, LangGraph and Sinuelo

Results and their reading: [`docs/comparison.md`](../../docs/comparison.md).

```sh
./bench/compare/run.sh --quick   # one round, small sizes: about a minute
./bench/compare/run.sh           # 3 rounds of the full matrix: about 25 minutes
./bench/compare/run.sh crash     # what each setup does after kill -9: about 7 minutes
```

Needs Go, Python 3.11+, Node 20+ and a Postgres whose user may create databases
(`--db`, or `BENCH_DATABASE_URL`; default `postgres://sinuelo:sinuelo@localhost:5432/postgres`).
The script creates a virtualenv in `bench/compare/.venv` (`BENCH_VENV` to change)
from `requirements.txt` and builds `bin/sinuelo`. The Python SDK is read from
`sdk/python/src` of this checkout, and the TypeScript SDK is built in `sdk/typescript`. It creates and drops databases named `sinuelo_cmp_*`. No model
provider is called.

To compare two builds, pass the older binary as `--before-bin`: it runs in the
same session and rotation, in `steps` and `long`. Numbers from different sessions
are not comparable.

Useful options: `--setups plain,sinuelo-sdk`, `--scenarios long --long-steps 1000`,
`--rounds`, `--delay-ms`, `--out`, and `--report results/full.json` to print the
tables of a results file. `compare.py -h` lists them.

| File | What |
|---|---|
| `fake_model.py` | the Anthropic Messages API: replies depend only on the conversation; records when each request arrived and each reply left, and what a prompt cache would read and write |
| `tools.py` | the tools, the same functions for every setup |
| `runner.py` | the client process: starts runs and waits for results |
| `setups/` | one module per setup; `base.py` says how to add one (DBOS, Temporal) |
| `compare.py` | orchestration, measurement and the tables |
| `crash.py` | the crash checks |
| `results/` | the `*.json` files tracked by git are the published raw results; logs and other runs are ignored by git |

Each cell (one setup, one scenario, one round) gets a fresh database and fresh
processes, runs a warm-up that is thrown away, then the measured runs. The order
of the setups rotates and reverses between rounds. Environment variables pass
through to every process, so `SINUELO_WORKER_CONCURRENCY=100` measures a
non-default Sinuelo; do not mix such numbers with the default ones.

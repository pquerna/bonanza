# MEASUREMENT ONLY: scripts behind docs/query-measurements.md

Snapshots of the scripts that produced the numbers in
`docs/query-measurements.md`. They are not maintained tools. They
hard-code the paths of the measuring machine:

| path | contents |
|---|---|
| `/home/user/qm/bin` | `demo`, `demo.runfiles` and `bonanza_bazel` copied from `bazel-bin`, with a diagnostics server (`:999<SHARD>`) added to `bonanza_storage_shard.jsonnet` |
| `/home/user/qm/bb-storage` | bb-storage at `eschouten/bonanza` (e96be66) |
| `/home/user/qm/selfhost` | `distdir_addon.py` (serves github.com archives from `/tmp/distdir`) |
| `/home/user/qm/venv` | a virtualenv with `mitmproxy` |

- `cluster.sh fresh|start|stop` starts or stops the demo cluster through `run_cluster.sh`.
- `qrun.py` runs one `bonanza_bazel` command and records wall time, time to the first stdout line, line count, CPU per process and Prometheus metrics before and after.
- `analyze.py` turns the metric differences into a table.
- `tables.py` produces the tables of the document.
- `matrix.sh`, `matrix_c.sh`, `pass2.sh`, `profile.sh` and `buildcmp.sh` are the experiments.

# The cost of `bazel query` in Bonanza, measured on bb-storage

Input for the design of parallel query evaluation (Fable). All numbers
were taken on 2026-12-12 on the demo cluster, querying and building
bb-storage.

## Summary

- **A cold query is dominated by materialising external repositories,
  not by query evaluation.** For `deps(//cmd/bb_storage)` (131 s cold),
  the QueryExpansion, Target and TargetDirectDependencies functions
  together spend about 2.3 s in ComputeValue. Worker CPU (repository
  rules, mostly go_deps/gazelle) is 127 s, and the builder is about 30 %
  busy. For the deps-of-everything query (156–171 s cold), the builder
  profile puts 26 % of builder CPU in archive/file fetching and
  re-compression, 4 % in Package, 1.1 % in QueryExpansion and 0.6 % in
  TargetDirectDependencies.
- **An identical repeat costs 0.25–0.4 s, whatever the size of the
  query.** The top-level `QueryResult` key is found with a single
  ResolveTag, and nothing else is evaluated.
- **After a one-line BUILD edit, the cost grows with the size of the
  loaded graph, not with the size of the change.** `deps(U)` (7,998
  results) takes 7.7 s and creates 22,791 keys, of which only 148 are
  computed. The rest are cache lookups, at about 2 ResolveTag calls per
  key (45,900). The same holds for an "evaluation only" run of a new
  query over loaded packages: 4.5–6.5 s. In those runs, about 44 % of
  builder CPU is tag resolution, and 35 % of builder CPU is ed25519
  signature verification within it.
- **`deps()` is evaluated in a single QueryExpansion key as a
  level-synchronous BFS.** Every level that misses a dependency
  restarts the key: about 20 restarts for `deps(//cmd/bb_storage)`, the
  depth of the graph. Re-running the BFS on each restart is cheap at
  this size (QueryExpansion compute ≤ 1.6 s in total, restarts
  included). The issue is the critical path: depth × (latency of one
  level of TargetDirectDependencies lookups). In the evaluation-only
  runs, the builder uses about one core.
- **Time to first output equals wall time.** The client prints nothing
  until the whole `QueryResult` is available. Printing 8,000 labels
  takes under 0.1 s.
- **Query against build:** the cold build of `//cmd/bb_storage`
  creates 201,584 keys (11× the query's 18,468) and takes 392 s with
  226 s builder CPU. The query takes 131 s with 41 s builder CPU. For
  the whole universe, the build takes 672 s and `deps(U)` 156–171 s.
  After an edit, the query costs about half as much as the build
  (7.7 s against 14.4 s for the universe). A build does not make the
  query free. Run after the build, the query
  still takes 8.6 s: query uses unconfigured TargetDirectDependencies
  keys that a build never computes, and it loads 102 packages and
  237 targets that the configured build never needed (select() branches
  for other platforms). A query run first saves the following build
  122 s (270 s instead of 392 s): the external repos and packages are
  already in storage.
- **Failures:** `deps(//...)`, `rdeps(//..., …)` and
  `deps(//cmd/...) except deps(//pkg/...)` fail on bb-storage. Query has
  no `--keep_going`, so a single package that fails to load fails the
  whole query. Failures are not cached: a failing query re-evaluates at
  every invocation (1.6–5.6 s once warm). One of the failures was a
  reference leak in `rule()` on the missing-dependency path. It is fixed
  in a separate commit on this branch; see "Failures and unsupported
  operators" below.

## Setup

| item | value |
|---|---|
| machine | 4 vCPU (Intel Xeon @ 2.30 GHz), 15 GB RAM, Linux 6.18, one machine for all processes and the client |
| Bonanza | `sstriker/20261211-proto-fanout` (6c614db), plus the `rule()` leak fix and the measurement-only counters on this branch; built with Bazel 9.3.3 (`--distdir` from `claude/refgraph-tools`) |
| cluster | `//deployments/demo`: 1 builder, 1 scheduler, 1 fetcher, 1 worker + bb_runner, storage frontend + 4 shards (single replica, as on the base branch); shards given a diagnostics server on :9990–:9993 |
| workload | bb-storage `eschouten/bonanza` (e96be66), as in `docs/building_bb_storage.md` |
| client flags | those of `docs/building_bb_storage.md`, with `--repo_platform_os_name=linux --repo_platform_os_arch=amd64`; fetcher downloads of github.com archives served from the distdir by a local mitmproxy |
| builds only | bb-storage's `//tools/platforms:exec` is macOS/arm64; for the build comparison it was changed locally to linux/x86_64, or every Go action fails with exit code 126 on this Linux worker. The query measurements use the unmodified tree. |

Definitions:

- **cold**: all cluster processes stopped, `~/bonanza_demo` (storage,
  tags, caches) removed, cluster restarted, then the query is run.
- **warm**: the same command again, immediately after.
- **edit**: after a one-line BUILD edit that changes a target:
  `tags = ["qm-edit"],` added to `go_library(name = "util")` in
  `pkg/util/BUILD.bazel`. `//pkg/util` is a dependency of almost
  everything in bb-storage.
- **edit warm**: the same command again after the edit run.
- **wall / first line**: measured on the client around `bonanza_bazel`.
  "First line" is the time until the first byte on stdout. In every
  successful run, it is within 0.08 s of wall time, so the tables show
  wall time only.
- **CPU**: utime+stime of each process from `/proc`, after minus
  before. bb_runner includes its reaped children (repository-rule
  commands). The client (`bonanza_bazel`) used 0.7–1.2 s of CPU on every
  invocation, warm runs included; this is not shown in the tables.
- **keys / ComputeValue calls / restarts**: from builder metrics.
  `bonanza_evaluation_keys_created_total` existed already. This branch
  adds `bonanza_evaluation_computations_total{type,outcome}` and
  `…computation_seconds_total`, which count every call to
  `ComputeValue()` and its outcome (`ok`, `missing_dependency` (a
  restart), or `failed`). A key that was found in the cache creates a
  key state but no ComputeValue call.
- **QE**: `QueryExpansion` keys.
- **ResolveTag / hits**: `grpc_server_handled_total` of the frontend for
  `ResolveTag` (OK = hit, NotFound = miss).
- **objects written**: `bonanza_object_uploader_contents_size_bytes_count`
  on the frontend, summed over shards. **tags written**: `UpdateTag`
  calls on the shards.

`U` stands for `//pkg/... + //internal/... + //cmd/... except
filter("_container", //cmd/...)`: all of bb-storage except `//tools/...`,
the root package and the container image targets. Queries marked † are
run with `--noimplicit_deps`. Both choices are needed to get a
deps-of-everything query that succeeds; see "Failures and unsupported
operators" below. ‡ = `except filter("_container", //cmd/...)`.

Scripts: `tools/query-measurements/` (measurement-only commit). They
contain this machine's absolute paths.

The rows for `//...`, `deps(//cmd/bb_storage)`, `deps(//cmd/bb_storage, 2)`
and `kind(…)`, and the failures with the distroless error, came from a
build without the `rule()` leak fix. The fix only changes an error path
that those runs did not take. All other runs used the fixed build.

## Results per query

Each query was run on a fresh cluster as cold → warm → edit → edit warm.

| query | run | rc | wall s | results | builder CPU s | frontend CPU s | shards CPU s | worker+runner CPU s | keys | ComputeValue calls | of which restarts | QE keys | QE computed | QE restarts | ResolveTag | hits | objects written | tags written |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| `//...` | cold | 0 | 40.48 | 475 | 16.8 | 15.1 | 15.4 | 58.4 | 2977 | 5397 | 2420 | 84 | 84 | 169 | 7160 | 0 | 41895 | 8011 |
|  | warm | 0 | 0.27 | 475 | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
|  | edit | 0 | 1.12 | 475 | 0.8 | 1.0 | 0.9 | 0.0 | 2235 | 111 | 2 | 84 | 1 | 0 | 4714 | 4480 | 147 | 134 |
|  | edit warm | 0 | 0.24 | 475 | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
| `deps(//cmd/bb_storage)` | cold | 0 | 131.13 | 5055 | 41.3 | 52.1 | 52.1 | 127.3 | 18468 | 31629 | 13161 | 2 | 2 | 20 | 39574 | 0 | 130781 | 41904 |
|  | warm | 0 | 0.33 | 5055 | 0.0 | 0.1 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
|  | edit | 0 | 4.99 | 5055 | 4.4 | 6.5 | 5.6 | 0.0 | 15841 | 138 | 2 | 2 | 0 | 0 | 31975 | 31690 | 179 | 159 |
|  | edit warm | 0 | 0.31 | 5055 | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
| `deps(U)` † | cold | 0 | 170.57 | 7998 | 46.0 | 61.9 | 60.7 | 169.9 | 25576 | 43498 | 17922 | 95 | 95 | 195 | 54165 | 0 | 156332 | 56956 |
|  | warm | 0 | 0.42 | 7998 | 0.0 | 0.1 | 0.1 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
|  | edit | 0 | 7.69 | 7998 | 7.0 | 9.7 | 8.8 | 0.1 | 22791 | 148 | 2 | 94 | 1 | 0 | 45900 | 45592 | 202 | 175 |
|  | edit warm | 0 | 0.3 | 7998 | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
| `deps(//cmd/bb_storage, 2)` | cold | 0 | 7.6 | 103 | 4.4 | 4.2 | 4.6 | 0.7 | 1628 | 2537 | 909 | 2 | 2 | 5 | 4063 | 0 | 11220 | 4487 |
|  | warm | 0 | 0.26 | 103 | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
|  | edit | 0 | 0.67 | 103 | 0.4 | 0.5 | 0.4 | 0.0 | 1231 | 42 | 0 | 0 | 0 | 0 | 2551 | 2464 | 62 | 46 |
|  | edit warm | 0 | 0.25 | 103 | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
| `rdeps(U, //pkg/blobstore:blobstore)` † | cold | 0 | 168.65 | 79 | 45.4 | 61.5 | 61.0 | 166.0 | 25516 | 43259 | 17743 | 96 | 96 | 196 | 54045 | 0 | 156139 | 56835 |
|  | warm | 0 | 0.35 | 79 | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
|  | edit | 0 | 8.33 | 79 | 7.9 | 10.9 | 9.9 | 0.0 | 22732 | 148 | 2 | 95 | 1 | 0 | 45782 | 45474 | 202 | 175 |
|  | edit warm | 0 | 0.3 | 79 | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
| `kind(go_library, deps(//cmd/bb_storage))` | cold | 0 | 127.63 | 764 | 38.7 | 48.3 | 48.3 | 122.3 | 18437 | 31568 | 13131 | 3 | 3 | 21 | 39512 | 0 | 130778 | 41842 |
|  | warm | 0 | 0.3 | 764 | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
|  | edit | 0 | 5.07 | 764 | 4.5 | 6.3 | 5.6 | 0.0 | 15810 | 139 | 2 | 3 | 1 | 0 | 31915 | 31628 | 180 | 458 |
|  | edit warm | 0 | 0.26 | 764 | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
| `deps(//cmd/... ‡) except deps(//pkg/...)` † | cold | 0 | 163.53 | 2837 | 44.0 | 57.0 | 57.3 | 161.5 | 25524 | 43255 | 17731 | 87 | 87 | 194 | 54058 | 0 | 156284 | 56841 |
|  | warm | 0 | 0.28 | 2837 | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |
|  | edit | 0 | 6.83 | 2837 | 6.3 | 8.8 | 7.8 | 0.0 | 22743 | 148 | 2 | 87 | 1 | 0 | 45804 | 45496 | 202 | 175 |
|  | edit warm | 0 | 0.27 | 2837 | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 0 | 0 | 0 | 1 | 1 | 2 | 0 |

Repeatability of the cold runs: `//...` took 40.5 s and 37.3 s.
`deps(//cmd/bb_storage)` took 131.1 s and 128.5 s. `deps(U)` took
170.6 s, 155.3 s and 156.3 s. Expect about ±10 %.

### Where the cold time goes

Per key type, cold `deps(U)` †. "seconds" is the wall time summed over
all ComputeValue calls of that type. Calls run concurrently, so this is
not CPU time. For RawActionResult, it is the time spent waiting for
remote execution.

| key type | keys | computed | restarts | seconds in ComputeValue |
|---|---|---|---|---|
| RawActionResult (repository rules and module extensions on the worker) | 372 | 372 | 0 | 3557.6 |
| HttpFileContents | 638 | 638 | 19 | 172.1 |
| ArchiveContents | 35 | 35 | 0 | 24.1 |
| Package | 1177 | 1177 | 2808 | 11.1 |
| SourceTree | 3774 | 3774 | 3274 | 8.4 |
| CompiledBzlFile | 647 | 647 | 1196 | 2.9 |
| Target | 7998 | 7998 | 1124 | 1.4 |
| TargetDirectDependencies | 7998 | 7998 | 8160 | 1.2 |
| QueryExpansion | 95 | 95 | 195 | 0.8 |
| (all other types, 46 in total) | 2842 | | | 2.9 (largest: ModuleRoughBuildList, 1.0) |

Builder CPU profile of a cold `deps(U)` † (separate run: 156 s wall,
42 s builder CPU; consecutive 10 s profiles merged, 39.8 s of samples).
Shares are of builder CPU samples; the rows overlap.

| component (pprof `-focus`) | share |
|---|---|
| ComputeValue of all types (`computingValueState.evaluate`) | 35.8 % |
| … HttpFileContents + HttpArchiveContents + ArchiveContents | 25.9 % |
| … SourceTree, FilesInPackage, Glob, Directory | 4.6 % |
| … Package | 4.1 % |
| … CompiledBzlFile | 2.8 % |
| … QueryExpansion | 1.1 % |
| … Target | 0.9 % |
| … TargetDirectDependencies | 0.6 % |
| zstd compression of written objects (`canonicalzstd`) | 15.1 % |
| GC and allocation | 13.2 % |
| uploading values and objects | 11.2 % |
| gRPC transport | 7.8 % |
| flate/zip/tar decompression of fetched archives | 7.5 % |
| Starlark interpreter | 5.3 % |
| ed25519 (tag signatures) | 3.5 % |

On a cold run, the builder is about 27 % busy (42 s CPU in 156 s), and
the cluster as a whole is bound by the worker and fetcher. Query
evaluation proper (QueryExpansion, Target, TargetDirectDependencies) is
under 3 % of builder CPU.

### "Evaluation only": a new query over loaded packages

These runs measure the evaluator and the cache with the repos, packages
and targets already in storage. A fresh cluster was warmed up with
`deps(U)` † and `deps(//cmd/bb_storage)`. Each query was then run once
with an inner target pattern changed by `- //doc/...` (`doc/` contains
no packages). The results are the same, but the outer QueryExpansion
keys are new.

| query | rc | wall s | results | builder CPU s | frontend CPU s | shards CPU s | keys | ComputeValue calls | of which restarts | QE keys | QE computed | QE restarts | ResolveTag | hits |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| `//... - //doc/...` | 0 | 1.09 | 475 | 0.6 | 0.7 | 0.6 | 2036 | 135 | 79 | 85 | 5 | 10 | 4094 | 3960 |
| `deps(//cmd/bb_storage - //doc/...)` | 0 | 4.53 | 5055 | 4.1 | 4.9 | 4.5 | 15597 | 33 | 27 | 4 | 3 | 21 | 31200 | 31182 |
| `deps(//cmd/bb_storage - //doc/..., 2)` | 0 | 0.54 | 103 | 0.2 | 0.3 | 0.3 | 1060 | 8 | 6 | 4 | 1 | 4 | 2125 | 2116 |
| `kind(go_library, deps(//cmd/bb_storage - //doc/...))` | 0 | 3.67 | 764 | 3.2 | 4.2 | 3.8 | 15566 | 13 | 5 | 5 | 1 | 2 | 31137 | 31116 |
| `deps(U - //doc/...)` † | 0 | 6.52 | 7998 | 5.9 | 7.5 | 6.8 | 22544 | 24 | 19 | 96 | 4 | 16 | 45093 | 45078 |
| `rdeps(U - //doc/..., //pkg/blobstore:blobstore)` † | 0 | 5.57 | 79 | 5.3 | 6.1 | 5.7 | 22483 | 19 | 16 | 96 | 2 | 14 | 44971 | 44960 |
| `deps(//cmd/... - //doc/... ‡) except deps(//pkg/... - //doc/...)` † | 0 | 5.51 | 2837 | 5.5 | 6.3 | 5.8 | 22501 | 40 | 31 | 95 | 5 | 28 | 45007 | 44984 |

Builder profile of these runs (`deps(U - //doc/...)`; the
`deps(//cmd/bb_storage - //doc/...)` run in parentheses):

| component | share of builder CPU |
|---|---|
| tag resolution (`storage/tag/grpc.(*resolver).ResolveTag`) | 43.8 % (46.4 %) |
| … ed25519 signature verification within it | 35.1 % (34.2 %) |
| cache lookups of keys (`lookingUpValueState`) | 27.5 % (26.4 %) |
| ComputeValue of all types | 7.8 % (14.8 %) |
| … QueryExpansion | 7.3 % (14.0 %) |
| GC and allocation | 13.6 % (7.0 %) |
| gRPC transport | 10.7 % (12.4 %) |

With everything cached, cost is linear in the number of keys reached:
about 2 ResolveTag calls and 0.25–0.3 ms of builder CPU per key.
Frontend and shard CPU are about the same again. On this 4-vCPU
machine, builder, frontend and shards together saturate the machine.
The same mechanism sets the cost of the edit runs above.

## Failures and unsupported operators

Queries that fail on bb-storage. Each failure fails the whole query
(there is no `--keep_going` for query):

| query | error | cause |
|---|---|---|
| `deps(//...)`, `rdeps(//..., //pkg/blobstore:blobstore)`, `deps(//cmd/...) except deps(//pkg/...)` | `native.alias() got unexpected keyword argument 'target_compatible_with'` in `@@…distroless_static//:BUILD.bazel` | The container image targets in `//cmd/*` reach the rules_oci distroless repo, and Bonanza's `alias()` does not accept `target_compatible_with`. The cold run took 334 s before failing, with 254 s of builder CPU. |
| `deps(//... except filter("_container", //cmd/...))` | `leaked 1 metadata values after failing with error: invalid argument "deps": … failed to resolve apparent repo "org_golang_x_tools_go_vcs": missing dependency` in `@@gazelle+//language/go` | Bug: `rule()` did not discard the reference patcher of the attributes it had already encoded when a later attribute returned ErrMissingDependency. The leak checker then turned the restart into a hard failure. **Fixed on this branch** in "Release encoded attribute values when a rule attribute fails to encode". `macro()` already did this correctly. |
| the same query after the fix | `Error in package: function can only be invoked before rule targets` in `@@gazelle++…go_deps+com_github_google_safeopen//:BUILD.bazel` | gazelle-generated BUILD file calls `package()` after a rule. Not investigated. |
| `deps(U)` with implicit deps | `Error in fail:` from `_removed_rule_failure` (`win_cc_binary`) in `@@bazel_tools+//src/tools/launcher` | Unconfigured `deps()` follows the implicit dependencies of `go_test` into the Windows launcher, which uses a rule that Bonanza removed. Hence `--noimplicit_deps` for the queries marked †. |

Failed evaluations are not cached. After a 334 s cold failure, the same
failing `deps(//...)` took 2.6 s, and 1.6–2.1 s after the edit, every
time. Failing set-operation queries took 4.3–5.6 s per repeat.

Operators. Each probe ran against a warmed cluster; the parser-level
rejections ran in 0.25–0.3 s.

| operator | status |
|---|---|
| `somepath`, `allpaths`, `buildfiles`, `loadfiles`, `same_pkg_direct_rdeps` | parsed, then fail in the evaluator: "… is not supported yet" |
| `rbuildfiles`, `allrdeps` (and the other Sky Query functions) | rejected by the parser: "requires Sky Query, which is not supported" |
| `deps`, `deps(x, n)`, `rdeps`, `rdeps(u, x, n)`, `kind`, `filter`, `tests`, `siblings`, `some`, `visible`, `labels`, `attr`, `let`, `+`, `-`/`except`, `^`/`intersect` | work |
| `attr(visibility, public, //pkg/util:all)` | returns no results. Bazel matches `visibility`; not compared against Bazel here. |

## Query against build of the same targets

Both used the linux exec platform (see Setup). A = build first, then
query. B = query first, then build. C = the `U` universe.

| run | rc | wall s | results | builder CPU s | frontend CPU s | shards CPU s | worker+runner CPU s | keys | ComputeValue calls | of which restarts | ResolveTag | hits | objects written | tags written |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| A: `build //cmd/bb_storage`, cold | 0 | 392.13 | – | 225.6 | 218.9 | 258.7 | 504.8 | 201584 | 321575 | 119991 | 434114 | 2 | 610959 | 470499 |
| A: same build, warm | 0 | 0.28 | – | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 1 | 1 | 2 | 0 |
| A: `query deps(//cmd/bb_storage)` after the build | 0 | 8.6 | 5055 | 6.5 | 9.1 | 10.7 | 0.3 | 15906 | 11752 | 5902 | 31923 | 20112 | 12842 | 11922 |
| A: `query //...` after the build | 0 | 0.92 | 475 | 0.7 | 0.8 | 0.8 | 0.0 | 2113 | 828 | 515 | 4334 | 3600 | 974 | 886 |
| A: build after the edit | 0 | 8.05 | – | 8.2 | 9.6 | 9.2 | 0.1 | 22771 | 240 | 2 | 46141 | 45601 | 342 | 312 |
| A: query `deps(//cmd/bb_storage)` after the edit | 0 | 4.07 | 5055 | 3.9 | 5.0 | 4.6 | 0.0 | 15593 | 1 | 0 | 31197 | 31190 | 18 | 6 |
| B: `query deps(//cmd/bb_storage)`, cold | 0 | 128.53 | 5055 | 38.7 | 48.8 | 48.3 | 124.9 | 18468 | 31600 | 13132 | 39574 | 0 | 130780 | 41904 |
| B: `build //cmd/bb_storage` after the query | 0 | 269.84 | – | 179.8 | 166.7 | 201.6 | 372.4 | 199360 | 300338 | 111372 | 427139 | 20790 | 491684 | 440517 |
| C: `build` of the `U` universe (`//pkg/... //internal/...` + the four `//cmd` binaries), cold | 0 | 672.25 | – | 415.8 | 312.1 | 390.4 | 1191.1 | 295806 | 474457 | 178651 | 634707 | 2 | 894679 | 687812 |
| C: same build, warm | 0 | 0.31 | – | 0.0 | 0.0 | 0.0 | 0.0 | 1 | 0 | 0 | 1 | 1 | 2 | 0 |
| C: `query deps(U)` † after the build | 0 | 10.85 | 7998 | 8.9 | 11.9 | 14.9 | 0.3 | 22597 | 16700 | 8455 | 45211 | 28704 | 17825 | 16574 |
| C: same build after the edit | 0 | 14.41 | – | 15.4 | 17.0 | 17.2 | 0.1 | 37051 | 323 | 2 | 75408 | 74431 | 743 | 671 |

What the query after the build computed (A), against the cold query:

| key type | keys | computed after build | computed cold |
|---|---|---|---|
| TargetDirectDependencies | 5055 | 5055 | 5055 |
| Target | 5055 | 237 | 5055 |
| Package | 948 | 102 | 948 |
| SourceTree | 3182 | 206 | 3182 |
| CanonicalRepoName | 205 | 197 | 1199 |
| HttpFileContents, RawActionResult, … | | 0 | |

The largest key types of the cold build: VisibleTarget (44,225),
TargetProviders (37,810), TargetIncomingEdgeTransition (37,654), Target
(21,161), ConfiguredTarget (20,893; 76.7 s in ComputeValue),
SourceTree (14,386), RawActionResult (1,347 actions; 5,125 s waiting
for execution).

Conclusions on cost:

- Cold, `deps(//cmd/bb_storage)` is about 3× cheaper than building
  `//cmd/bb_storage` in wall time (131 s against 392 s) and 4–5.5×
  cheaper in builder and storage CPU. It reaches 11× fewer keys (18k
  against 202k), because it never configures targets or runs compile
  actions. For the whole `U` universe, the gap widens: `deps(U)` takes
  156–171 s against 672 s for the build, 42–46 s of builder CPU against
  416 s, and 25.6k keys against 296k.
- A build does not make the query cheap. The query needs
  `TargetDirectDependencies`, which no build computes, and it needs the
  packages and targets of every `select()` branch, which a configured
  build skips. After the build, the query still recomputed 5,055 TDD
  keys, 237 targets and 102 packages, at a cost of 8.6 s. That is the
  same order as an "evaluation only" query (4.5 s) and about 1/15 of a
  cold query. For `U`, the figure is 10.9 s, against 6.5 s for an
  evaluation-only run.
- Conversely, a query run first does help the build. It saves 122 s
  (31 %), the repos and packages that both need.
- After a one-line edit, the build of `//cmd/bb_storage` costs 8.1 s,
  and `deps(//cmd/bb_storage)` costs 4.1 s. For `U`, the build costs
  14.4 s and `deps(U)` costs 7.7 s. All four are dominated by
  revalidating the cached graph (46k, 31k, 75k and 46k ResolveTag
  calls) rather than by recomputation (240, 1, 323 and 148 ComputeValue
  calls). An incremental query costs about half an incremental build of
  the same targets.

## Observations for a parallel query design

1. **Cold-start latency is not in the evaluator.** The cold critical
   path runs through module resolution, go_deps/gazelle repository
   rules on the worker, and archive fetching and recompression. Speeding
   up QueryExpansion cannot move the cold numbers much. What can is
   overlapping package loading with repo materialisation: issuing the
   TDD/Target/Package lookups for a whole BFS level at once already does
   this, but per level.
2. **Warm and incremental latency is per-key cache-lookup cost times the
   number of keys reached.** It runs at about 2 ResolveTag calls per
   key, with ed25519 verification at about a third of builder CPU. A
   design that consults fewer keys would help more than evaluating the
   same keys in parallel. Examples: a cached closure per package, or a
   frontier/graphlet that validates a subgraph with one lookup. The
   machine here was already saturated by builder, frontend and shards
   in these runs.
3. **`deps()` is one key with about one restart per graph level.** At
   bb-storage's size, the repeated BFS work is negligible: under 1.6 s
   of QueryExpansion compute per query, restarts included. The cost is
   serialisation: each level waits for the slowest TDD of the previous
   level before the next level's keys are even requested. A
   decomposition into per-target or per-package closure keys would let
   levels overlap and make the closure itself cacheable at a finer
   grain. Today, an edit to `//pkg/util` forces revalidation of all
   15.8k keys under `deps(//cmd/bb_storage)`, although the
   QueryExpansion value itself is a cache hit (QE computed = 0 in the
   edit run).
4. **Per-package keys already parallelise target-pattern expansion.**
   `//...` uses 84 QueryExpansion keys, one per package, and is the
   cheapest query in every phase.
5. **`rdeps(u, x)` costs a full `deps(u)`.** The universe closure is
   computed and inverted in one key. The 79 results cost as much as
   7,998. Reusing a cached `deps(u)` (shared with `deps(U)` here) is
   what makes it affordable. A parallel design should keep that sharing.
6. **Set operations cost the union of their operands.** The operands
   are separate keys, evaluated concurrently, and merged as B-trees.
   `except` over two overlapping closures cost the same as `deps(U)`.
7. **`include_implicit_deps` is part of the TDD key.** Switching the
   flag recomputes every TDD key. After `deps(U)` †,
   `deps(//cmd/bb_storage)` with implicit deps still ran 12,274
   ComputeValue calls and took 7.7 s.
8. **There is no streaming to the client.** Time to first output equals
   wall time for every query. Streaming only pays off if the evaluator
   can produce a sorted prefix early, which the B-tree merge of
   per-package results could do for `//...`-style queries.
9. **Robustness matters as much as speed on real repos.** Three of the
   seven requested queries fail on bb-storage as written. One failing
   package anywhere in the closure fails the query, and failures are
   recomputed on every invocation.

## Reproduction

```sh
# Bonanza at this branch, measurement-only commit included
bazel --output_base=… build --distdir=/tmp/distdir //deployments/demo:demo //cmd/bonanza_bazel
# copy bazel-bin/deployments/demo/{demo,demo.runfiles} and bonanza_bazel to one directory,
# add a diagnostics server to bonanza_storage_shard.jsonnet (port 999<SHARD>), then:
tools/query-measurements/matrix.sh   <out>   # //..., deps(//cmd/bb_storage), deps(.., 2), kind, (failing) deps(//...), rdeps, except
tools/query-measurements/matrix_c.sh <out>   # deps(U), rdeps(U, ..), except with --noimplicit_deps
tools/query-measurements/pass2.sh    <out>   # evaluation only, profiles, operator probes
tools/query-measurements/profile.sh  <out>   # builder CPU profile of cold deps(U)
tools/query-measurements/buildcmp.sh <out>   # query against build
tools/query-measurements/analyze.py  <out>   # tables
```

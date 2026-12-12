# Reproducibility of a bb-storage build (2026-12-12)

Question: two cold single-builder builds of bb-storage `//cmd/bb_storage` (`runs/single` and `runs/single2` in `proto-fanout.md` §7.3) stored different results for 4,348 of 201,584 keys. Why, and does it matter for caching?

## Summary

- **One root cause covers 4,342 of the 4,348 keys, and it is in Bonanza.**
  - The value of `RawActionResult` is the worker's `command.Result`. That message includes the worker thread that ran the action (`worker_id`) and the runner's resource usage (`auxiliary_metadata`, i.e. rusage). Both differ on every execution, so the value differs for **every** action, even when all its outputs are byte-identical.
  - A graphlet embeds the evaluations of its dependencies, values included. The keys that depend on `RawActionResult` (`ActionResult`, `SuccessfulActionResult`, `TargetActionResult`, and on the repository side `SourceTree`, `RepoPlatformHostPath`, `StableInputRootPath` and `ModuleExtensionRepos`) therefore get a different graphlet, i.e. a different LookupResult. **Their values are identical.**
- **Two causes outside Bonanza's evaluation**, both in repository fetching:
  - `git_repository` (the `git_override` of `bazel_remote_apis`): `.git/index` holds file stat times, and the reflog holds a timestamp and the worker's git identity. The follow-up `git` commands run as separate actions with that `.git` directory in their input root, so their keys differ: the 3 + 3 keys stored by only one run.
  - `cc_configure` of `rules_cc` runs `gcc -v`, whose stderr names random `/tmp/cc*.s` files. 1 `ActionResult` value differs.
- **All 973 build actions produced byte-identical outputs and logs in both runs:** 801 Go compiles, 43 links and binaries, 34 code generators, and the JavaScript actions. The toolchains are reproducible here: no timestamps, absolute paths or build IDs.
- `RepoPlatformHostPath` (captures of `/usr/lib/jvm/java-21-openjdk-amd64/...` for `rules_java`'s local JDK) and `StableInputRootPath` (`/root/bonanza_demo/bonanza_worker_mount/c6add83b-…/root`) are host-dependent by design, but their values were **identical** across the runs. They appear in the list only through the `RawActionResult` cascade.
- **Cache impact.** An identical rebuild against the same storage, by any builder, misses nothing. Differences cost only when an action is executed again, and then they cost key re-evaluations, not executions (§4).

## 1. Method

The stored-results dumps only hold fingerprints, so a scratch build of the builder recorded more:
- for every action: its result metadata, a listing of its outputs and logs with content references, and the contents themselves;
- the target, host path or platform of each action.

It is a few lines in `ActionResult`, `TargetActionResult`, `RepoPlatformHostPath` and `StableInputRootPath`, in a detached worktree, and is not committed. Two fresh single-builder builds (A and B, empty storage each) were compared:
- **Stored results.** For each key, does the value fingerprint differ (a real value difference), or only the LookupResult (the graphlet, which embeds dependency evaluations)?
- **Actions.** Outputs and logs file by file, and contents for the files that differ.

The two runs reproduce the earlier pair exactly: the same types and the same counts.

## 2. What differs

| key type | value differs | only LookupResult differs | total keys | cause |
|---|---|---|---|---|
| `RawActionResult` | **1,344** | 0 | 1,347 | worker thread and rusage in `command.Result` (§3.1) |
| `ActionResult` | **2** | 1,342 | 1,347 | 2: git and `cc -v` outputs (§3.2, §3.3); the rest: cascade |
| `TargetActionResult` | 0 | 973 | 973 | cascade |
| `SuccessfulActionResult` | 0 | 502 (503 in the earlier pair) | 1,013 | cascade |
| `SourceTree` | 0 | 145 | 14,386 | cascade (repository fetches) |
| `RepoPlatformHostPath` | 0 | 37 | 37 | cascade |
| `StableInputRootPath` | 0 | 1 | 1 | cascade |
| `ModuleExtensionRepos` | 0 | 1 | 33 | cascade |
| `ActionResult`, `RawActionResult` in one run only | | | 3 + 3 per run | git follow-up actions (§3.2) |

Of the 1,347 actions per run, 1,344 have the same key in both runs. Of those, **1,342 have identical exit codes, logs and output files**; only their `worker_id` and rusage differ. The other 2 are below.

Affected actions:
- **Build actions, 973.** By outputs: 801 Go compiles (`.a` and `.imports`), 43 binaries (`.bin`), 34 code generators (`.go`), and JavaScript and TypeScript actions. Targets are mostly `@@com_github_buildbarn_bb_storage+//...`, `@@protobuf+`, `@@googleapis+` and `@@bazel_remote_apis+`.
- **Repository-rule actions, 374.** npm package extraction (`.tgz`, `.json`), go module fetches (`.go`, `.bazel`), `cc_configure`, and `git`.

## 3. Root causes

### 3.1 Execution metadata in `RawActionResult` (Bonanza)

`pkg/model/command/local_executor.go` builds the `command.Result` of an action:

- `worker_id` holds the worker's ID properties. In this deployment that is `host=vm` and `thread=N`, the runner thread that happened to run the action (1,007 of 1,344 actions ran on a different thread in the two runs).
- `auxiliary_metadata` holds `runResponse.ResourceUsage`: rusage, CPU times and maximum RSS, which differ on every run.
- `log_timings` is deterministic: a zero delay and the log sizes.

`ComputeRawActionResultValue` (`pkg/model/analysis/raw_action_result.go`) stores a reference to this `Result` as the value of `RawActionResult`. `ComputeActionResultValue` (`action_result.go`) keeps only the exit code and outputs, so `ActionResult` values are equal.

The split does not cut off the difference, though:
- The graphlet of `ActionResult` contains the evaluation of its dependency `RawActionResult`, including its value (`Graphlet.dependency_evaluations`, `pkg/proto/model/evaluation/evaluation.pr`).
- `SuccessfulActionResult` and `RawActionResult` are not in the frontier, so they are nested into the graphlets of their parents. Through that nesting, `TargetActionResult` (execution tier) and the repository-side keys (`SourceTree`, `RepoPlatformHostPath`, `StableInputRootPath`, `ModuleExtensionRepos`) also embed it.
- The cascade stops at the next unit: units' values are equal, and graphlets above them record those values.

**Proposed fix.** Keep execution metadata out of the value that dependents embed. Either:

1. in `ComputeRawActionResultValue`, store a `Result` that contains only `status`, `exit_code` and `outputs_reference`. `worker_id`, `auxiliary_metadata` and `log_timings` still reach the client through the execution event stream (progress), where they belong; or
2. in `local_executor.go`, move `worker_id` and `auxiliary_metadata` out of `Result` into a separate execution-metadata object, referenced from the completion event and not from `Result`.

Option 1 is local and does not change the worker protocol. Either way, `RawActionResult` values become functions of the action's outputs, and 4,342 of the 4,348 differences disappear. Two things lose the metadata if it is stripped: the browser's view of a cached `RawActionResult`, and anything that reads rusage from the cache. Nothing in `pkg/model/analysis` does.

### 3.2 `git_repository` (rules; Bonanza ships the rule)

`bb-storage`'s `MODULE.bazel` uses `git_override` for `bazel_remote_apis`. That runs `git_repository` from `bazel_tools`, embedded in Bonanza at `pkg/bazelclient/embeddedmodules/bazel_tools/tools/build_defs/repo/git.bzl` and `git_worker.bzl`.

The rule runs `init`, `fetch`, `reset --hard`, `clean` and two `git log` commands, each as its own `repository_ctx.execute`, i.e. its own action. In Bonanza, each of these actions is cached and keyed by its input root, which includes `.git`. After the `reset` action:
- `.git/index` differs in the stat fields of 991 bytes (ctime and mtime of every file);
- `.git/logs/HEAD` and `.git/logs/refs/heads/master` contain the time of the reset and the committer identity of the worker's environment. Here that is `Claude <noreply@anthropic.com>`, taken from the container's global git configuration, because repository actions run with the host's `HOME`.

The next 3 actions therefore have different keys in every fetch: the 3 + 3 keys seen in one run only. `.git` is deleted at the end (`ctx.delete(".git")`), so the repository's contents, `SourceTree`, are identical.

**Proposed fix**, in Bonanza's embedded `git_worker.bzl`: run the whole sequence (`init`, `fetch`, `reset`, `log`, and `rm -rf .git` unless needed) in one `execute` call that prints the commit and date, so `.git` never becomes an input of another action. Also run repository actions with a fixed `HOME` and `GIT_CONFIG_NOSYSTEM=1`, so the worker's identity does not leak into outputs. This is a hermeticity issue of the worker environment in general, not only of `git`.

### 3.3 `gcc -v` in `cc_configure` (inherent)

`rules_cc`'s `cc_configure` runs the compiler with `-v` to find include directories (`builtin_include_directory_paths`). gcc names its temporary files `/tmp/ccXXXXXX.s/.o/.res` at random, and they appear in stderr. Bonanza stores stderr in `Outputs.logs`, so the `ActionResult` value differs. The parsed include directories are the same, so `local_config_cc` is identical and the difference stops there.

Nothing to fix in Bonanza. Optionally, keeping logs apart from output files (a separate reference in `ActionResult`) would let consumers that only read output files ignore nondeterministic logs.

### 3.4 Host-dependent keys

- `RepoPlatformHostPath`: 37 captures of `/usr/lib/jvm/java-21-openjdk-amd64/...`, the local JDK of `rules_java`.
- `StableInputRootPath`: the worker's stable input root, `/root/bonanza_demo/bonanza_worker_mount/c6add83b-eeae-4755-9dde-68ad80fed342/root`. The UUID is a constant (`repoRuleStableInputRootPathUUID`); the prefix is the worker's mount path.

Both were identical across the two runs. They depend on the worker's host by design: a worker with another JDK or mount path yields other values, and every repository whose outputs embed the stable path changes with it. Workers of one repo platform should therefore share the same mount path. Within one deployment they are reproducible.

### 3.5 Not found

- No timestamps, absolute paths, temporary paths, random IDs or build IDs in any build action's outputs.
- No ordering differences, and no nondeterminism in Bonanza's encoding, map iteration or Starlark evaluation: all analysis and loading keys (`ConfiguredTarget`, `Package`, `CompiledBzlFile`, ...) were identical.

## 4. Cache impact

- **Identical rebuild against the same storage, by the same or another builder: no misses.** A lookup validates a graphlet against the values of its dependencies, which it obtains from the same cache. Each key stored the first time is consistent with the dependencies stored the first time.
- **Fresh or another storage:** everything misses anyway; nondeterminism adds nothing.
- **An action executed again while its dependents' entries remain.** This happens after eviction of its `RawActionResult` entry, when two builders or fan-out tasks race on the same action, or when a lookup misses for another reason. The new `RawActionResult` value invalidates every graphlet that embeds the old one. Per action that is its `ActionResult`, usually its `SuccessfulActionResult`, and its `TargetActionResult` or repository-side key: about 2.2 keys, re-evaluated cheaply. Then the cascade stops, because those values are equal. If all 1,344 actions ran again, about 3,000 keys would be re-evaluated, with **no** extra executions.
- **Genuinely extra executions:** the 3 git follow-up actions per fetch of a `git_repository`, because their keys differ every time the fetch actions run. Nothing else.
- **For fan-out and identity checks:** two builders or tasks that evaluate the same action write different `RawActionResult` values, and a parent may embed either one. This is why the identity check of `proto-fanout.md` §7.3 needs a control run. With fix 3.1, the control would differ only in the git and `gcc -v` keys.

## 5. Recommendations

| | where | effect |
|---|---|---|
| strip `worker_id` and `auxiliary_metadata` from the stored `Result` (§3.1, option 1) | `pkg/model/analysis/raw_action_result.go`, `ComputeRawActionResultValue` | removes 4,342 of 4,348 differences, and the re-evaluation cascade after re-executions |
| run `git_repository`'s steps in one action; fixed `HOME`, no system or global git config | `pkg/bazelclient/embeddedmodules/bazel_tools/tools/build_defs/repo/git_worker.bzl`, worker environment | removes the 3 extra executions per git fetch, and the leak of the worker's identity |
| same mount path on all workers of a repo platform | deployment | keeps repository outputs that embed the stable input root path equal across workers |
| optional: logs apart from output files in `ActionResult` | `action_result.go`, `analysis.pr` | makes consumers of output files immune to nondeterministic logs, such as `gcc -v` |

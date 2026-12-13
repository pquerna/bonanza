# Fan-out prototype, stages 0-3, and follow-up (2026-12-12)

Branch `sstriker/20261211-proto-fanout` on the fork `sstriker/bonanza`, based on `sstriker/20261211-proto-frontier` (`d467bc6f`). Design: `fanout-design.md` (§3.2, §4, §4.5, §10, §11), `f6-design.md` §4.4, `frontier-set-recommendation.md`, `perf-int.md` (branch `claude/refgraph-tools`).

| commit | stage |
|---|---|
| `daa3029` | 0: key counts and heap per key, exported as metrics |
| `78579f5` | 1: bound one builder |
| `2696337` | 2: units, whole-input entries, waiting keys, outcomes, lease coverage for deep hits |
| `ee42724` | 3: coordinator, tasks that never wait, collapsed mode, `BONANZA_PROTO_FANOUT` |
| `dde1c93` | test fix: the depth-first admission bound no longer depends on timing |
| `0f1c30a` | merge of perf-base `ac84ff12` (#78) |
| `ccb229d` | follow-up 1: cut summaries, so that stored deep entries no longer depend on scheduling or hits; coordinator race fix |
| `a3b58e3` | follow-up 1: cut keys of an equal stop set taken from recorded entries (found by batching) |
| `41c87dc` | follow-up 2: batches by route hash; `RemoteFanOutBatchRunner` submitting tasks to other builders |
| `fc13011` | follow-up 2: two builder crashes found on the cluster; stored-results dumps for comparing runs |
| `c4f292d` | follow-up 2: demo deployment with several builders |
| `88ad794` | follow-up 2: a latent analysis crash that fan-out exposed |
| `3a98067` | follow-up 1: cuts of units kept, so that cut summaries are not quadratic (found on bb-storage) |
| `317bdb6` | follow-up 2: coordinator cycle check once per unit (found on bb-storage) |
| `567e646` | follow-up 2: key types in stored-results dumps |

The follow-up (§7) answers the review of the first version:

- The gap in stored deep entries (first version's §5 item 1 and §6 question 1) is closed. The same tags are stored whichever entries hit.
- Tasks run on other builders.
- The identity check ran on the demo cluster with bb-storage: 0 mismatches over 178,197 keys, duplication 1.027, 40 task runs per 1,000 keys.
- The `force` build of bb-storage did not complete: the last analysis task exceeded the object height limit (§7.4 item 1).

Checks: `bazel test //...` (Bazel 9.3.3, `--distdir` with the hash-verified archives of `claude/refgraph-tools`) passes 57 of 57 targets at the head (`567e646`), and `reformat` leaves no diff there. The rest of this paragraph is about the first version. For each stage, the full suite was run on that stage's tree and passed. For stages 2 and 3, the evaluation package changed once more after that run: a fallback for delegated keys without variable dependencies, and a timing-dependent comparison in a test. Only `//pkg/model/evaluation:evaluation_test` was run again before those commits. `//pkg/model/evaluation:evaluation_test` also passes 10 runs in a row, and 3 runs under the race detector with no race reported. `bazel run @com_github_buildbarn_bb_storage//tools:reformat` leaves no diff; it also generated the `.pb.go` changes of stages 2 and 3.

**What was run where.** Stages 0-3 were checked with an in-process multi-evaluator harness; those numbers are marked **(harness)**. The follow-up ran bb-storage `//cmd/bb_storage` on the demo cluster in this container: twice with one builder, and with `force` on two task builders plus a coordinator (§7.3). The bb-storage checks of the first version (bytes per key at the peak, collapsed CPU-seconds) were still not measured; the integration tree's benchmark of `collapsed` against off covers the latter.

## 1. Results against the checks

| stage | check (fanout-design.md §11 or the task) | result |
|---|---|---|
| 0 | bytes per key at the peak | metrics exported, so they can be read on a cluster. Bytes retained per key after a build, measured in the harness before stage 1 (20,011 keys): 831 cold and 1,926 warm, as committed, or 756 and 1,880-1,883 with the test's own data excluded (stage-0 code with the corrected test of stage 1, two runs) **(harness)** |
| 1 | live key state per key drops; target about 250 B on bb-storage | 460 B cold and 452 B warm at the stage-1 commit; 521 and 484 at the head, where stage 2 adds 32 B per key **(harness)**. Target not reached; breakdown in §3 |
| 1 | (extra) peak of blocked keys, 1,000 keys with 10 private dependencies each | first in, first out 898-1,002; depth first 28-41 **(harness)** |
| 2 | resolves to re-validate a finished unit | 1 (test `OneResolvePerFinishedUnit`) |
| 2 | extra tag writes on a cold build | + number of unit keys: 3 for 3 units (test `OneTagPerUnit`) |
| 2 | leases: a deep hit keeps alive what it skips | after a no-op build and the removal of every object not reachable from a tag it resolved or updated, an edit rebuilds only the 3 changed keys. With coverage disabled, the 2 clean keys are recomputed as well (negative control, run by hand, not committed) |
| 3 | identity with `force` and 2 or more evaluators: mismatches | **0** mismatches and 0 missing keys, with 2 and with 4 tasks at a time, and with escalation keeping half the units (key → value fingerprint → LookupResult reference, 110 keys) **(harness)** |
| 3 | collapsed mode, generous budget, against a single builder | evaluations that yield a value, tag resolves and tag writes are equal: ratio **1.00** (e.g. 290 / 290 resolves) **(harness)**. CPU-seconds on bb-storage: not measured |
| 3 | duplication factor under `force` | **1.00-1.01** for evaluations that yield a value (109-110 / 109). Counting calls that returned "missing dependency" too: 2.5 (513-519 / 202) **(harness)** |
| 3 | task runs per 1,000 keys under `force` | **788-822** (93-97 runs for 50 units; key count 118) **(harness)**. Design model for single-key tasks: 380-670 |
| 3 | (extra) escalation that keeps half the units | duplication 1.60 for evaluations that yield a value **(harness)**. See §5 |
| 3 | (extra) tags stored under `force` against a single builder | first version: 297 against 333 **(harness)**, the 36 missing being tiered deep entries and cut lists of 18 units. After the follow-up: identical sets (§7.1) |
| F | identity on bb-storage, `force` on 2 task builders against a single builder | **0** mismatches over 178,197 keys, beyond the 4,348 keys that two single runs also disagree on (§7.3). The build failed at its end (§7.4 item 1) |
| F | duplication factor and task runs per 1,000 keys on bb-storage | **1.027**; **40** with batches of up to 64 units (§7.3) |
| F | wall time and CPU per process on bb-storage | single 689-766 s; `force` 4,600 s on a shared 4-CPU machine, builder CPU 720 → 5,850 s (§7.3) |

Rows marked F are checks of the follow-up. Harness (`recursive_computer_fanout_identity_test.go`): an in-memory object and tag store shared by every RecursiveComputer. 8 overridden keys, 30 units of a "low" tier, 60 keys that are not units, 20 units of a "high" tier whose deep entries stop at "low", and a root. Single builder: one RecursiveComputer. Fan-out: a `FanOutCoordinator` over the root's RecursiveComputer, with `InProcessFanOutBatchRunner` running each task in a new RecursiveComputer. What each RecursiveComputer stored is read with `GetStoredResults()`. The graph is small and the unit costs are artificial. Like the design's models, it gives direction, not predictions.

## 2. Stage 0: instrumentation (`daa3029`)

Built:

- `RecursiveComputer.GetStatistics()`: key states, blocked (with exact peak), queued, evaluating, evaluated/uploading, completed and (from stage 2) waiting keys.
- The executor samples these values and the heap occupied by objects once per second during an action. It reads the heap from `runtime/metrics`, which does not stop the world.
- Metrics: `bonanza_evaluation_keys_created_total{type}`, `bonanza_evaluation_key_states{state}`, `bonanza_evaluation_heap_objects_bytes`, `bonanza_evaluation_action_peak{value}` (blocked_keys, key_states, heap_objects_bytes above the start of the action, key_states_at_peak_heap, heap_bytes_per_key), histogram `bonanza_evaluation_action_peak_heap_bytes_per_key`.
- `TestRecursiveComputerKeyStateMemory`: heap retained per key by a RecursiveComputer after evaluating and uploading 20,000 frontier keys (cold), and after obtaining all of them from the cache (warm).

Enable: always on.

Caveat: heap per key from the sampler includes pools and garbage. It is the design's "bytes per computed key", not live key state. Live key state is what the test measures.

## 3. Stage 1: bound one builder (`78579f5`)

Built:

- **Depth-first admission.** Queues are last in, first out. `BONANZA_PROTO_BOUND=0` restores first in, first out. All tests pass in both orders.
- **Stubs after upload.** Fields needed only while a key is evaluated or uploaded move to `keyStateEvaluation`, which is dropped once the upload is done. The completed list becomes a counter. `KeyState` goes from 288 to 128 bytes.
- **Interned key type names**, indexed by the marshaled type, so no string is allocated per key.
- **Key messages:** stored as a copy of their marshaled bytes and outgoing references, and parsed on demand. Before, a key from a cache entry was a view that kept the whole decoded entry alive after the parsed object pool evicted it.

Deviation: the task says "re-fetched instead of retained". They are not re-fetched from storage. No stored object holds a key at a location that is cheaper to refer to than the key itself: a decodable reference plus an index is 72-80 B, against about 50-100 B for a key. The retention problem is solved by the copy.

Where the remaining bytes go (warm, profile at the stage-1 commit): KeyState 128, its map entry about 76, key message about 96 (copy and slice), value state after upload 160 (192 from stage 2, which adds the lease references), hoisted list about 24. Reaching about 250 B needs the design's stub: drop the value state of unit keys to their 40 B `DependenciesHashRecord` reference, and look them up again through their whole-input entry when a parent asks. That is one resolve per re-read, so it needs a cache (F3) and was not built.

Not done: dropping `ks.object` under pressure (design stage 1, not in the task's list), a memory budget.

## 4. Stage 2: what must change before fan-out (`2696337`)

Built:

- **Unit types** = G plus `TargetCompletion` (new tier `completion`, whole-input entry only). Never nested or settled through (all three places, from the frontier prototype). The never-nested hash in `ActionTagKeyData` changes accordingly.
- **Whole-input entry for every unit key** (`Frontier.WithWholeInputEntries()`), written whoever evaluates the key, per the user's decision. It reuses the deep-entry machinery with the empty stop set: the cut is all overridden keys. `BONANZA_PROTO_FRONTIER=nowholeinput` turns it off.
- **Outcomes stop at unit keys** (with whole-input entries on): requested keys and their hoisted closure up to and including units, except below units that failed, because errors are not stored.
- **Waiting value state.** A `FanOutRouter` decides which units are delegated. A delegated unit is looked up only through its whole-input entry (or, for keys without variable dependencies, the value in its initial entry). On a miss it waits and is not queued. **Cycle-detector fix:** blocked keys that wait only on waiting keys are not a cycle. The computer is then stalled, and `WaitForEvaluation` returns `ErrStalled`. `ResumeWaitingKey` (lookup again; evaluate locally on a miss) and `FailWaitingKey` are the ways out.
- **Lease coverage for deep hits** (f6-design §4.4): new field `LookupResult.HitDeep.covered_lookup_results`, a sorted B-tree of references. For each key strictly between K and its cut it holds either:
  - the lookup results that a lookup of that key needs: the initial entry, any missing-dependency entries on the graphlet chain, and the graphlet; or
  - if the key has a deep entry whose stop set contains this one, that entry and its cut list, after which the walk continues from that entry's cut.

  K's own lookup results and finer entries are referenced too, so entries are now written fine to coarse. Value states record the references of their lookup chain. Writing a deep entry waits until the keys between K and its cut are uploaded; this is free of deadlock because keys are uploaded in evaluation order and dependencies are evaluated first. Metric: `bonanza_evaluation_frontier_deep_entry_covered_lookup_results`.

Enable: on by default with the frontier. `BONANZA_PROTO_FRONTIER=0` turns all of it off, `=nodeep` keeps only never-nest, `=nowholeinput` keeps the deep entries of G without whole-input entries or the outcome change.

Costs, not measured on bb-storage:

- One tag per unit key per input state, and one extra resolve per visited unit in edit builds, where the whole-input entry misses.
- The lease references: 32 B per key for the slice header, plus about 72 B per reference with deep entries on (usually one: the initial entry).
- The size of the covered lists for the requested key on a large graph. The walk stops at units that have whole-input entries, so the list is bounded by the keys between the root and the nearest units, not by the graph.

Missing: deep entry objects are not functions of content. They refer to initial entries, which are merged over time. Their tag keys and the hits they return are functions of content.

## 5. Stage 3: fan-out mechanism (`ee42724`)

Built:

- `Action.fan_out` (`FanOut`: `failed_keys` with the other task's `Result.Failure`, `local_keys` to break cycles). `ActionTagKeyData` is built by `NewActionTagKeyData()`, which only reads the chunking parameters. `TestFanOutNotInTagKey` checks that `fan_out` does not change it.
- `Result.needed_keys` (key, route hash = first 8 bytes of the key reference's hash).
- `FanOutCoordinator`: the builder that received the client's action. It keeps a table of units in flight. When its own RecursiveComputer stalls, it creates a single-key task per waiting unit, and resumes or fails the unit when the task ends. A task that needs units waits in the table until they are done and then runs again; its earlier work is in the cache. Cycles between tasks are run locally in one task. Concurrency is bounded by a slot count.
- `InProcessFanOutBatchRunner`: one new RecursiveComputer per task run, with tags flushed after each run so that others can resolve them. A builder that receives an action with `fan_out` runs it as a task (`runFanOutBatch`) and returns `needed_keys`, so a remote coordinator could drive it.
- `EscalatingFanOutRouter`: starts collapsed (nothing delegated). It escalates once, never back, when either the object heap reaches `BONANZA_PROTO_FANOUT_HEAP_BUDGET`, or the build has run for `BONANZA_PROTO_FANOUT_ESCALATE_AFTER` while more keys are queued than are being evaluated. After that, units whose lookups have not started are delegated, except one share in `BONANZA_PROTO_FANOUT_EVALUATORS` (default 2), selected by route hash, which the coordinator keeps. Metrics: `bonanza_evaluation_fanout_task_runs_total{outcome}`, `bonanza_evaluation_fanout_escalations_total{reason}`.

How to enable, in the builder's environment:

| `BONANZA_PROTO_FANOUT` | behaviour |
|---|---|
| unset or anything else | off: evaluation as before; `fan_out` in an action is ignored |
| `collapsed` | coordinator in-process; escalation enabled by the two variables above (neither set: never escalates) |
| `force` | every unit is delegated to in-process tasks from the start (testing) |

What is missing:

1. ~~Tiered deep entries through a delegated unit.~~ Fixed in the follow-up (§7.1).
2. ~~No remote runner.~~ Built in the follow-up (§7.2).
3. Not done from stage 3: merged progress of tasks, the root client's invocation keys for tasks, retries of tasks lost to infrastructure, keeping a task's state between runs. Batches by bucket were added in the follow-up (§7.2).
4. Escalation that keeps a share inline duplicated 1.60 times in the harness, against 1.00 for `force`. The coordinator and the tasks evaluate the keys under the units the coordinator kept and the units it delegated. This is the burst that §4.5 asks stage 3 to measure.

## 6. Questions for the maintainer

1. ~~Tiered entries through whole-input hits.~~ Resolved with the third option, cut summaries in whole-input entries (§7.1). Remaining question: their size on deep graphs (§7.4).
2. **Lease references** cost a slice per key (32 B) and one reference per lookup chain. Is that acceptable? The alternative is F6 §4.7: put cut lists into `Initial`, and cover only frontier entries.
3. **Key messages**: compact copies instead of re-fetching (§3). Acceptable?
4. **`Action.fan_out`** changes the action digest and nothing else (design question 6). The prototype assumes this is acceptable.
5. **Outcomes stop at unit keys**, except below failed units. `bonanza_browser` was not checked.
6. **Depth-first admission by default?** It changes no stored data. It is on, with `BONANZA_PROTO_BOUND=0` to turn it off.
7. Where should tasks run: a builder platform queue reached with the builder's own client key, or a separate one? And whose invocation keys should tasks carry (design questions 3 and 4)?

## 7. Follow-up

### 7.1 Stored deep entries no longer depend on hits (`ccb229d`, `a3b58e3`, `3a98067`)

The gap (first version's §5 item 1): a key whose cut for a tiered stop set passes through a unit obtained from that unit's whole-input entry could not compute the cut, because the keys below the unit were never visited. Its tiered entries and cut lists were then not written, under `force` and in a single builder alike.

Fix, the third option of the first version's question 1:

- **Cut summaries.** The whole-input entry of a unit carries the unit's cuts for the coarser stop sets that do not contain its tier: new field `LookupResult.HitDeep.cut_summaries`, one `CutSummary` (stop set hash, keys, `DependenciesHashRecord` references) per stop set. A parent whose walk reaches a unit obtained through a whole-input hit reads the summary once (one object read, kept with the key's deep entry) and adds the keys in it to its cut, instead of the keys below the unit that it never visited. Lease coverage refers to the whole-input entry for those keys.
- **Entries of an equal stop set** (`a3b58e3`): where the walk reaches a key with a recorded entry of the same stop set, the entry's cut keys are taken as they are. Before, the walk continued from them, which failed for keys that were only known through a summary. Batching found this.
- **Cuts of units are kept** (`3a98067`): computing the summaries walked the graph below each unit once per stop set, which is quadratic. On bb-storage, a task of 45,000 keys spent all its CPU time in these walks. A unit's cut is now computed once per stop set, and walks of parents take it instead of visiting the keys below again.

Test `TestFanOutStoredTags` **(harness)** compares the set of tags stored, i.e. all entries including tiered deep entries and cut lists:

| build | tags | missing | extra |
|---|---|---|---|
| single builder, cold | 338 | | |
| single builder, two "high" units built before, so the build obtains them and the units below them through whole-input entries | 344 (= the 338 + the 6 that the two earlier builds store for their own roots) | 0 | 0 |
| `force`, 2 and 4 evaluators, batches of 1 and of up to 64 units | 338 | 0 | 0 |

`TestFanOutIdentity` now also reports tags: 333 against 333 in every configuration (first version: 297). Its other numbers are unchanged: 0 mismatches, duplication 1.00-1.01 for evaluations that yield a value, collapsed ratio 1.00.

### 7.2 Tasks on other builders (`41c87dc`, `fc13011`, `c4f292d`, `317bdb6`, `567e646`)

- **Batches by route-key bucket** (design §6.2). The coordinator groups ready units by route hash modulo the number of evaluators, and submits each group as one task of up to `BONANZA_PROTO_FANOUT_BATCH_SIZE` units (default 64). A batch that fails is run again one unit per task, so that the failure is attributed to the right unit. In the harness, batches of up to 64 bring task runs per 1,000 keys from 788-822 down to 271-500.
- **`RemoteFanOutBatchRunner`.** It builds an evaluation `Action` from the coordinator's action: same overrides and chunking parameters, the batch as requested keys, and `fan_out` with the failed and local keys. It uploads the action and executes it on the builder platform through the builder's own execution client, which `cmd/bonanza_builder` now passes to the executor. Then it reads `needed_keys` or the failure from the result. It is used when `BONANZA_PROTO_FANOUT_BUILDER_PKIX_PUBLIC_KEY` (base64 PKIX public key of the builder platform) is set; otherwise tasks run in-process as before.
- **Demo deployment.** `BONANZA_DEMO_BUILDERS=n` starts n builders. Each builder gets its own metrics port (9980, then 9971, 9972, ...), file pool and worker ID, and accepts the builders' execution client certificate, so that builders can submit tasks to each other. One builder runs the client's action and becomes the coordinator; the scheduler gives tasks to the others.
- **Dumps.** With `BONANZA_PROTO_FANOUT_DUMP_DIR` set, each action and task writes one line per key it stored: key, value fingerprint, LookupResult reference, computed or cached, and key type.
- **Fixes found on the cluster**:
  - `GetProgress` dereferenced evaluation state that stage 1 drops after upload;
  - `computeCut` unlocked the lock twice when its context was cancelled;
  - analysis dereferenced Starlark value encoders that were not available yet (`88ad794`). This bug was already there; fan-out exposed it by making units available in a different order;
  - the coordinator's cycle check searched the task graph once per needed key and unit (`317bdb6`). Near the end of a build it kept the coordinator busy while the task builders were idle.

### 7.3 bb-storage on the demo cluster

Setup:

- The demo cluster in this container: 4 CPUs and 15 GiB, all processes on one machine. Wall times therefore show overhead, not speed-up.
- bb-storage at `eschouten/bonanza` (`e96be66`), since `main` registers no exec platform. Its exec platform was set to linux/x86_64 in the local checkout only.
- The storage frontend's `maximumUnfinalizedParentsLimit` was raised to 100,000 / 1 GiB in the copied runfiles only, because outputs exceed the demo's 16 MiB.
- Each run starts from a fresh cluster (empty storage) and builds `//cmd/bb_storage` cold. `force` runs with 3 builders and 2 evaluators: one coordinator and two task builders, batches of up to 64 units.

**Identity.** Two single-builder runs of the same tree do not store the same results. They differ on 4,348 of 201,584 keys:

| key type | keys |
|---|---|
| `ActionResult` | 1,344 |
| `RawActionResult` | 1,344 |
| `TargetActionResult` | 973 |
| `SuccessfulActionResult` | 503 |
| `SourceTree` | 145 |
| `RepoPlatformHostPath` | 37 |
| `ModuleExtensionRepos` | 1 |
| `StableInputRootPath` | 1 |

Each run also stores 6 `ActionResult` and `RawActionResult` keys that the other does not. These keys are nondeterministic without fan-out; their causes were not investigated. The identity check therefore compares `force` with the first single run, key → value fingerprint → LookupResult reference, on the keys that the two single runs agree on.

Results (CPU-seconds per process, summed over shards; builder roles in brackets):

| run | wall | builders | storage shards | storage frontend | worker | scheduler, fetcher | outcome |
|---|---|---|---|---|---|---|---|
| single builder | 766 s | 734 | 627 | 437 | 189 | 4, 10 | built |
| single builder, control | 689 s | 709 | 623 | 428 | 184 | 4, 10 | built |
| `force`, 3 builders, head (`567e646`) | 4,600 s | 2,553 (tasks), 3,299 (tasks), 21 (coordinator) | 1,590 | 1,588 | 77 | 14, 10 | **failed at the end of analysis** (object height, §7.4 item 1) |
| `force`, 3 builders, before `317bdb6` | 5,383 s, stopped | 2,176 (tasks), 3,516 (tasks), 886 (coordinator) | 1,522 | 1,514 | 85 | 15, 10 | stopped: coordinator busy in the cycle check, task builders idle |

Identity, `force` (head) against the first single run:

- **Mismatches: 0** on the 178,197 keys that `force` stored before failing. The value fingerprint and LookupResult reference are identical for every key that the two single runs agree on.
- 946 keys differ, all of them among the 4,348 keys that the two single runs also disagree on (`RawActionResult` and `ActionResult` 371 each, `SourceTree` 145, `RepoPlatformHostPath` 37, `SuccessfulActionResult` 20, 2 others).
- 6 extra keys (`ActionResult`, `RawActionResult`), as in the control.
- 23,392 keys are missing: those of the execution phase (`SourceTree`, `FileRoot`, `TargetOutput`, `TargetAction*`, ...), which the failed build never reached.
- The run stopped before `317bdb6` gives the same: 0 mismatches over 181,168 keys.

Other numbers for the `force` run at the head:

| | |
|---|---|
| units | 31,593 |
| task runs | 8,150 (4,444 done, 3,701 needed keys, 4 failed, 1 failed batch) |
| unit runs | 65,424, i.e. 2.07 per unit and 8.0 per task run |
| task runs per 1,000 keys | **40** (8,150 per 201,584 keys of the single build), against 271-500 in the harness. Batches of up to 64 units carry this |
| duplication factor | **1.027**: 182,990 records of a computed value for 178,197 distinct keys |
| key states created by the two task builders | 3.17 million, against 201,584 for a single build (15.7 times). Most are keys that are not units, looked up again in every task that needs them: `HttpFileContents` 848,885 (single build: 679), `VisibleTarget` 736,792 (44,225), `Target` 697,449 (21,161), `TargetProvider` 285,644 (4,440) |

All processes share 4 CPUs, so the wall times show overhead, not speed-up. Builder CPU went from about 720 to about 5,850 CPU-seconds and storage CPU from about 1,060 to 3,180. The lookups above account for most of the difference. Profiles of the task builders show the rest in computing cuts, mostly merging the cut summaries of units obtained through whole-input hits (§7.4 item 2).

### 7.4 Open issues

1. **Object height under `force` (blocks a complete `force` build of bb-storage).** The task that analyses the top-level target failed to upload its results: "Outgoing reference at index 0 has height 255, which is too high". Its deep entries refer to covered lookup results, which refer to the deep entries of units below, and so on. In a single builder, a walk that crosses an evaluated unit covers that unit's own lookup chain. When the unit was obtained through a whole-input hit, the walk covers the unit's whole-input entry instead, and that entry covers the whole-input entries below it. The harness shows the effect: tags and graphlets are identical, but 34-38 of 338 tags point to deep-entry objects with different covered lists. The maximum object height is 24-31 under `force` against 21 for a cold single build. On bb-storage's deeper graph this reaches 255. The single build did not reach it, but its height also grows with graph depth. Options:
   - cover the lookup chain of a hit unit, as when it is evaluated;
   - flatten covered lists instead of nesting entries;
   - keep leases by another means (F6 §4.7).

   This is a design decision, so it was not changed here. Related: the first version's note that deep entry objects are not functions of content.
2. **Cut summary size.** Summaries are flat lists. A unit's cut for a coarse stop set contains every key of that tier below it, such as all source files, and each parent merges its children's lists. The run above completed, but merging was the largest item in the task builders' profiles. Storing summaries as references to the children's summaries would bound this, at the cost of reads when a parent computes its cut.
3. **Lookups of keys that are not units in every task** (15.7 times the key states, above). This is the lookup term of the design's model (§5.1). Stage 4's F3 cache of hits and route affinity address it. Batches already bring task runs per 1,000 keys to 40.
4. **Nondeterministic keys without fan-out.** Two single-builder runs disagree on 4,348 keys of bb-storage, mostly action results. Any identity check needs a control run until this is understood.
5. `TestRecursiveComputerDepthFirstAdmission` failed once in 10 runs (first in, first out peak 485, bound 500). It has not failed in the other 15 runs or in `bazel test //...`. The test compares timing-dependent peaks; this change does not touch its code.
6. Not done: route affinity, the F3 cache, retries of lost tasks, merged progress. The coordinator does not run tasks itself, so with n builders, n − 1 run tasks.

## 8. Cost of whole-input entries in edits, and how to cut it

Asked after the perf-int benchmark: each bb-storage edit adds 18,258 resolves and 18,258 tag writes, and edit 2 goes from 582 lookups on the critical path to 18,840. Edits take 22 s and 16 s against 9 s and 4 s with `BONANZA_PROTO_FRONTIER=nowholeinput`, and cold builder CPU is up 25-30%. This section is analysis only: no behaviour was changed.

### 8.1 Why nearly every evaluated unit writes a new whole-input entry

- A whole-input entry is keyed by the unit's key and the hash of the values of **all overridden keys** (its cut is the overridden keys).
- A build has exactly one overridden key: `BuildSpecification` (`pkg/bazelclient/commands/build/do_build.go`), whose value contains the workspace tree. Any edit therefore changes the tag key of the whole-input entry of **every** unit.
- `WithWholeInputEntries()` puts the empty stop set first in every tier's list, so every unit that an edit visits:
  - resolves its whole-input entry first, which is always a miss;
  - after evaluation, or after a hit on a tiered entry, writes a new one. `uploadDeepEntries` writes every stop set coarser than the one that hit, and the empty stop set is the coarsest.
- Only units obtained through a whole-input hit write nothing, and in an edit there are none.

The 18,258 resolves and writes are the units that edit 2 visits. Cold, there are 43,504: `frontier_deep_lookups_total{stop_set="overrides",outcome="Miss"}` = `frontier_deep_entries_written_total{stop_set="overrides"}` = 43,504.

Keying the entry by only the overridden keys a unit depends on does not help: every unit depends on `BuildSpecification`. Whole-input entries therefore pay off only:

1. when exactly the same input state recurs. For the build as a whole, the requested key's whole-build entry of proto-frontier already covers this;
2. **within one fan-out build**, where they are how a task or the coordinator finds a unit that another task completed. This is their only use that the edit benchmark does not already cover.

### 8.2 Where cold builder CPU goes (head, single builder, bb-storage, 541 CPU-s profiled)

| | CPU-s | share |
|---|---|---|
| `uploadDeepEntries` in total | 238 | 44% |
| of which cut summaries in whole-input entries (key B-trees 87, cut walks 51) | 140 | 26% |
| of which covered-lookup-result B-trees (lease coverage, all deep entries) | 81 | 15% |
| of which tiered cuts, cut lists and storing entries | 16 | 3% |
| computing values (`ComputeValue` and friends) | 90 | 17% |

The perf-int tree (`0f1c30a`) predates the cut summaries. Its +25-30% matches the coverage lists plus the whole-input writes. The cut summaries would add more on top of that.

### 8.3 Options

Rule kept throughout: what is stored depends on content only, not on mode, scheduling or which entries hit. That rules out writing whole-input entries only in fan-out mode. It also rules out skipping them for units that were "merely re-evaluated", e.g. obtained through a tiered hit: the stored set would then depend on which entries hit, which `TestFanOutStoredTags` forbids.

**A. Drop per-unit whole-input entries; fan-out finds units through their tiered entries (recommended).**
- Keep only the requested key's whole-build entry, as on proto-frontier.
- A delegated unit is looked up through its tiered deep entry: read the cut list, evaluate the cut keys (lower units, which the task usually needs anyway), resolve the entry. Tiers without deep entries use the ordinary initial lookup; source keys have few dependencies. The completion tier gets a stop set of all tiers instead of a whole-input entry.

Effects:
- Edits: the 18,258 resolves and writes go. This is `nowholeinput` (9 s and 4 s) plus the fan-out lookup change.
- Cold: 43,504 fewer resolves and writes, and the cut summaries go, which is 26% of cold builder CPU at the head.
- Cut summaries (§7.4 item 2) disappear altogether. They exist only because a parent's walk can cross a unit obtained through the empty stop set. The tier stop sets of `pkg/model/analysis/frontier.go` are nested: source ⊂ source+repo ⊂ … ⊂ all. A walk for stop set S therefore only crosses units, hit or not, whose stop set contains S, and can continue from their cut. This is what `computeCutLocked` requires, so no summary is needed.
- Object height (§7.4 item 1): the whole-input links in coverage chains go. Those links are what put `force` above 255 on bb-storage. Height then grows with unit depth only through tiered entries covering child entries, as in the single build that completed. Option C bounds it for deeper graphs.

Cost: resuming a delegated unit takes a few lookups (cut list, cut keys, entry) instead of one resolve. This happens only in fan-out builds, and mostly for keys the task needs anyway.

**B. Keep the writes, read whole-input entries only when fan-out is active (interim).**
- What is stored is unchanged: reads may depend on mode.
- This takes the 18,258 resolves off the edit critical path in off and collapsed modes, but leaves the 18,258 writes and all cold costs, cut summaries included.
- It is a small change in `deepLookingUpValueState.evaluate` (skip stop-set index 0 unless a router is set), if a quick win is wanted before A.

**C. Bound coverage height: flatten when nesting gets deep.**
- A deep entry covers a child's deep entry while that entry's height is below a threshold (e.g. 64). Above the threshold, it covers the child's own lookup chain (initial, missing-dependency entries, graphlet) and the keys between, as when they were evaluated.
- Height stays bounded on any graph depth, and lists grow only where chains are deep. It depends on heights, which derive from content, so the rule holds.
- With A, this is only needed for graphs deeper than bb-storage. Without A, it is required for `force`.
- Alternative: F6 §4.7, cut lists in `Initial` and coverage of frontier entries only.

**D. Fold into the existing deep entry, or a build manifest in the whole-build entry.** This does not help fan-out: the manifest would be written at the end of the build, too late for in-build sharing.

**Lease coverage** (15% cold): A and C don't remove it. Whether its cost is worth what it protects (F6 §4.4) is a separate question. The covered lists are rebuilt for every entry from fine to coarse, and a cache of the covered list per unit and stop set, like the kept cuts of `3a98067`, would likely halve it. That was not measured.

### 8.4 How the three issues relate

| | whole-input entries (edits) | object height (§7.4.1) | cut summary size (§7.4.2) |
|---|---|---|---|
| cause | entries keyed by the whole workspace | deep entries covering whole-input entries, which cover more whole-input entries | parents crossing units obtained through the empty stop set |
| A removes it | yes | the whole-input part; the tiered chain remains, as in single builds | yes, summaries are not needed |
| B | resolves only | no | no |
| C | no | yes | no |

Recommendation: A, plus C as a guard. B is the interim step if A has to wait. None of these is implemented. The defaults are as before: whole-input entries on with the frontier, and `nowholeinput` to turn them off.

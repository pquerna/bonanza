# Fan-out design review (2026-12-12)

Decision document for the follow-up of the fan-out prototype. Docs only: nothing in this branch changes code. An implementation session should be able to follow §4 to §6 without the documents below.

What was read:

- `docs/proto-fanout.md` at `7815fc5` (this branch's base), in full.
- `fanout-design.md`, `f6-design.md`, `frontier-set-recommendation.md`, `perf-int.md` on `claude/refgraph-tools` (`68265ea`).
- `docs/storage-exposure-review.md` on `sstriker/20261212-storage-exposure-review`, used as an additional criterion (§2.5).
- The code of `sstriker/20261211-proto-fanout` (`7815fc5`) and of the reviewed frontier branch `sstriker/20261211-frontier` (`74dda188`, commits `0165fe8` and `74dda18`): `pkg/model/evaluation/frontier.go`, `frontier_deep.go`, `fanout.go`, the upload path of `recursive_computer.go`, `pkg/model/analysis/frontier.go`, `cache.pr`, and the lease code under `pkg/storage/tag` and `pkg/storage/object/local`.

Nothing was built or run. Each claim is marked **C** (confirmed by reading the code or a measurement in the documents above) or **E** (my estimate or argument). Every E that the plan depends on has a check in §5 or §6.

The pushed copy of `perf-int.md` ends at §6. The coordinating session supplied the configuration and the numbers of §7(d); they are in §6.

## 1. Decisions

| # | decision |
|---|---|
| D1 | **Adopt option A.** No per-unit whole-input entries. The only entry keyed by all overridden values is the whole-build entry of the top tier. A delegated unit is looked up through the deep entries of its tier. |
| D2 | **No cut summaries.** Remove `CutSummary`, the summaries in `HitDeep`, and the code that reads and merges them. Take the cut walk of the reviewed frontier branch (`Frontier.stopsAt`). |
| D3 | **Requested keys are not special.** Take the "top" tier of `0165fe8` as it is. Remove `MarkRequestedKey` and `isRequested`. "Never delegate the keys this action requested" becomes a scheduling mark with no effect on what is stored. |
| D4 | **`TargetCompletion`** gets its own tier with one deep entry, at the stop set of the execution tier (source, repo, loading, analysis, execution). |
| D5 | **Units of a tier without deep entries (the source tier) are not delegated.** They are looked up, and computed on a miss, by whichever task needs them. |
| D6 | **Lease coverage is narrowed and nested, with a height guard.** A deep entry refers only to objects that are functions of content: its graphlet lookup result, its list of cut keys, its own next finer entry, and the deep entries of the units between it and its cut. It refers to no initial entries, no missing-dependency entries and no lookup results of keys that are not units. It refers to another entry only if that entry's height is at most 192. This replaces option C. |
| D7 | **Option B is not built.** D1 removes what it works around. |
| D8 | **A builder-local memo of units per build** makes repeated lookups of the same units by task runs on one builder cheap. It is soft state, never stored, and has no effect on stored entries. It is required if the measurement in step 8 of the plan exceeds its bound. |
| D9 | **Stage 4 stays as planned** (F3 and route affinity for keys that are not units), with D8 added to it. |
| D10 | **The benchmark gate of §6** must pass before the change is merged into the integration tree. |
| D11 | **Storage exposure is a criterion.** D1, D2 and D6 are the storage review's FO-1, FO-2 and FO-3. Its FO-4 to FO-7 are binding on this plan and on stage 4: the route hash never leaves a builder in plaintext, tasks carry no `stable_fingerprint`, a random nonce for tasks is optional and off by default, and the dump directory stays a test aid. |
| D12 | **Cut lists stay under the `DEEP_CUT` tag in this plan.** Moving them into `Initial` (the storage review's FR-1, F6 §4.7) is not included; §2.5 says why. |

## 2. Rationale

### 2.1 Question 1: is A sound, and what does fan-out lose?

**A is sound.** It removes entries and adds none, so the soundness argument is that of F6 §4.9 for the tier entries, unchanged. It also fits the binding principles better than either choice of fanout-design §13 question 1: with D3, which entries exist depends on key types alone, so it cannot depend on which keys a task happened to request (C: `executor.go:464-469` has to special-case this today).

**The fan-out branch as built cannot be combined with the reviewed frontier branch without A.** `WithWholeInputEntries()` puts the empty stop set first in the list of every tier (C: `frontier.go:177-183`). `stopsAt` stops a walk at any key whose tier's coarsest stop set does not contain the walked one (C: frontier branch, `frontier.go`, `stopsAt`). The empty set contains no other stop set. Every walk would therefore stop at the nearest unit of any tier, and every tier entry would become an all-tiers entry. A `ConfiguredTarget` hit would then no longer skip the configured targets below it, which is what F6's edit numbers rest on (E for the size of the effect; C for the mechanism).

**Checked against fanout-design.md:**

| design item | with A |
|---|---|
| Units (§1 item 1, §3.2 item 1) | Unchanged: the never-nested set is G, `TargetCompletion` and the top tier. |
| Whole-input entries (§1 item 2, §3.2 item 2) | Dropped for units. This is the one design item A gives up; see "what is lost" below. |
| Evaluators never wait (§1 item 3, §4.2) | Unchanged. A delegated unit that is not found goes to the waiting state as today. |
| Coordinator (§4.3) | The table is unchanged. Its own RecursiveComputer now holds key state for the units it looks up through tier entries; see loss 2. |
| Collapsed mode (§4.5) | Becomes exact. §4.5 accepted whole-input entries as a "stored-shape cost" that every build pays. With A that cost is zero, so collapsed, off and the frontier branch store and resolve the same things. |
| Routing, loss, failure (§6, §9) | Unchanged. |
| Outcomes stop at unit keys (§3.2 item 4) | Kept, but tied to "a frontier is configured", not to whole-input entries (C: `recursive_computer.go:900` ties it to `hasWholeInputEntries()` today). |

**Checked against f6-design.md:** A is F6 as written. F6 has the entry keyed by the overridden values for the requested key only (§1, §4.1). §4.3 (write a deep entry for every stop set when the key was obtained by any other route) is what makes edits cheap, and is unchanged. §4.4 is replaced by D6 (§2.2).

**What fan-out loses:**

1. **Finding a finished unit costs more than one resolve.** With A it costs two resolves (the list of cut keys, then the entry), after the keys in its cut are evaluated in the task.
   - For repo, loading and analysis units, the cut keys are lower-tier units that the parent needs in any case: the parent must hash the same keys to write its own tier entry, because what it stores may not depend on mode. Cut summaries delivered those values without lookups, at 26% of cold builder CPU (C: proto-fanout §8.2). A delivers them through the keys' own entries.
   - For execution and completion units and the top tier, the cut is the nearest units of any tier, and each of those is looked up the same way. A task that needs a high unit therefore walks the units below it as an edit build does: at most the 18,258 units an edit visits on bb-storage (C: §8.1), and the lower tiers at about 33,000 resolves without F1 (E: twice the 14,523 source, 138 repo and 2,070 loading keys of F6 §4.1).
   - This is paid once per RecursiveComputer. The prototype creates one per task run (C: proto-fanout §5), and there were 8,150 task runs on bb-storage. Without D8 I expect `force` to get slower, not faster (E). With D8 the cost is one walk of the lower tiers per builder per build, plus two resolves per unit found.
2. **A hit on a unit gives the parent less memory relief.** A whole-input hit needed no key state below the unit. A tier hit needs key state for the cut, and so on down. A task holds state for the units an edit walk visits below its batch, not for the 81% of keys that are not units. The coordinator is no longer free of evaluation state: it ends with a stub per visited unit (about 9% of keys on bb-storage). At 10^8 keys that is 10^7 stubs, 1.7 GB at the design's 170 B and 5 GB at today's 450-520 B (E). The top tier's fine stop sets need the values of all source keys below the root in any design that keeps the principles, so this is a property of the frontier set more than of A. It is open question 4.
3. **In-build sharing is kept.** Every evaluated key is uploaded, and the coordinator's table still ensures that a unit is in flight once. What changes is the price of the lookup (loss 1).
4. **Resuming a delegated unit is kept.** `ResumeWaitingKey` already runs the ordinary path and computes locally on a miss (C: `fanout.go:138-152`), so nothing depends on a particular entry existing.
5. **Finding units another task completed.** For a unit dropped from the table, the task that is submitted again finds it through its tier entry and returns. This costs loss 1 where it was one resolve.

**Is the extra cost acceptable?** Yes. In off and collapsed mode it is zero, and those are the modes the no-regression requirement is about. In fan-out it is bounded per builder with D8, and it removes 43,504 tag writes and as many resolves from a cold build and 18,258 of each from an edit (C: §8.1).

**Is there a better stored variant?** No.

- *Whole-input entries keyed by the overridden keys a unit depends on*: every unit depends on `BuildSpecification` (C: §8.1).
- *Keyed by the unit's own cut at an input-only stop set* (for example the module roots, or all source keys): this is F6's alternative D. It is sound, but a cut made only of inputs has no early cutoff. After a one-file edit, 61% of keys have a changed source key below them, mostly through three keys that read the root tree (C: F6 §2). Such entries would miss, and be rewritten, for most units on every edit, at two resolves each.
- *Keyed by the unit's own cut at its tier's stop set*: this is the tier entry A already uses.
- The reason is general. A lookup with no descent can only be keyed by what the builder knows before descending: the key and the overridden values. Anything finer needs values from below, which is a descent.

What does give a lookup with no descent, without storing anything, is D8: the same statement a whole-input entry makes ("this unit, under these inputs, has this result"), kept in the builder's memory for the duration of a build.

### 2.2 Question 2: lease coverage and object height

**A height guard is still needed with A, but not C as proposed.**

- The frontier review's result (a deep entry is one level above its graphlet lookup result) holds because that branch has no coverage. Any coverage that lets an entry refer to the entries of units below it brings back height that grows with the depth of the graph.
- A removes the whole-input links only. Entries of the same tier still chain: an analysis entry's cut stops at the loading tier, so the entries of the configured targets between are covered through each other. The longest `ConfiguredTarget` chain is 59 on bb-storage and is estimated at 200-500 at scale (C and E: fanout-design §5.1, §7). Each level adds one to three to the height (C: an entry refers to its covered list, which is inline when small and a B-tree when not). bb-storage fits. A deeper graph does not.

**The options, against three requirements: bounded height on any graph, cheaper than today's 15%, and entry objects that are functions of content.**

| option | verdict |
|---|---|
| Height threshold with flattening (C) | Rejected. Above the threshold every ancestor lists the lookup chains of all its tall descendants. That is the transitive closure of the upper part of the graph: free below the threshold, and the cost of flat lists above it. |
| Flat B-tree lists | Rejected. An analysis entry would list every analysis unit in its closure. Closures of configured targets have a mean of 14,057 keys (C: fanout-design §5.1), so this is tens of millions of references for 25,000 entries (E), far above today's 81 CPU-seconds. A canonical tree that shares structure between parent and child (a Merkle search tree) keeps the height at log n, but merging children whose sets overlap partly touches most nodes, so the CPU cost stays near that of flat lists (E). |
| Renewal through tags | Rejected. A lease here is not a duration. It is the time an object was written, compared with a cutoff that moves with the volume written to the store (C: `lease_tracker.go`, `tag/local/store.go:60-70`). A builder sees only `complete` from a resolve, so it cannot tell how long the tags a deep hit skips will stay alive. A sound version needs the storage protocol to renew a set of tags (F6's question 2 to the maintainer). That is a larger change than this follow-up, and is open question 2. |
| Only graphlet lookup results | Taken in part: it is the content-only half of D6. Alone, as on the frontier branch, it leaves the deep entries of skipped units uncovered, so after expiry a miss cascades through every unit below. |
| **D6** | Chosen. |

**D6 in detail.** The deep entry of key K for stop set S refers to:

1. the lookup result with K's graphlet (as today);
2. the lookup result with the list of K's cut keys for S, if there is one;
3. K's next finer deep entry, if K has one (only the top tier has several);
4. for each unit J that the coverage walk meets strictly between K and its cut: J's coarsest deep entry whose stop set contains S, provided that the height of that entry is at most 192. If that entry's stop set equals S, the walk stops at J. Otherwise it continues from that entry's cut. The walk starts at the cut of K's next finer entry if K has one, and at K otherwise.

Why this meets the requirements:

- **Content only.** Everything referenced is a function of the values of K's cut: graphlets and deep entries by construction, cut lists because they are a sorted list of keys. Initial and missing-dependency entries are not: they are merged with what is stored and carry a clock value (C: fanout-design §3.1). Today's covered lists contain them, which is why proto-fanout §4 notes that deep entry objects are not functions of content, and why 34-38 of 338 tags pointed to different objects under `force` (C: §7.4 item 1). A reference to one version of an initial entry also stops protecting the key as soon as another build merges a new version under the same tag.
- **Cost.** No list per key of the lookup results it read (32 B per key plus about 72 B per reference today, C: proto-fanout §4), and no B-trees over every key between a unit and its cut. What remains is one reference per pair of unit and nearest unit below it, gathered by the walk that already computes the cut. I expect about 1% of cold builder CPU against 15% (E; gate in §6).
- **Height.** At most 192, plus up to two levels for a list that spills, plus one for the entry, plus four for the chain of the top tier: 199. This holds on any graph, because the guard compares heights of objects, not depths of the graph.
- **Determinism.** A unit's deep entries are written before its value state becomes "uploaded" (C: `recursive_computer.go:468-478`), and the walk waits for the units it refers to (the existing `cutPending`). A parent therefore always sees the entries of its children, whether they were written in this build or obtained through a hit, and they are the same objects in both cases.

What D6 gives up, stated plainly:

- **Lookup chains of skipped keys are not kept alive.** F6 §4.4 wanted the initial entries and lookup results of every skipped key covered. With D6, if those expire while deep hits above them keep succeeding, a later build that misses every deep entry of a unit recomputes that unit and the keys between it and the nearest units below, where it would have looked them up. The cascade stops at the first unit whose deep entry hits, because those entries are covered. For the recorded source edit, the units that miss everything are the ones that are recomputed anyway (C: perf-int §5.1, one execution miss and six repo misses). The exposed case is a `BUILD` edit after a long run of source-only edits: the 5,000-6,500 configured targets that miss (C: F6 §4.11) would be analysed again once, where they would have been validated by lookups. This costs speed, never correctness.
- **Beyond the guard, coverage is partial.** On a graph whose chains of same-tier units make entries taller than 192, the entries above that height are not referenced by their parents. A counter reports this, and the gate requires it to be zero on bb-storage. It is open question 3.

### 2.3 Question 3: the "top" tier by key type

**It fits F6's intent better than `MarkRequestedKey` did.** F6 §1 says which keys get deep entries "is declared per key type", and then made the requested key an exception. The exception made stored entries depend on the request: the same key stored different entries when requested and when reached as a dependency. `BuildResult` and `QueryResult` are the keys clients request, so client builds store what F6 intended, and nothing depends on the request any more.

**Fan-out works with it, given three changes:**

- `shouldDelegate` uses `!ks.isRequested` (C: `fanout.go:62`). Replace it by setting `evaluateLocally` on the requested keys of every action. This is scheduling only.
- The special case in the executor that withholds `MarkRequestedKey` from tasks (C: `executor.go:464-469`) goes away: a task's requested keys are units of other tiers and have their tiers' entries by type.
- Per-unit whole-input entries must go, as shown in §2.1.

Top-tier keys are in the never-nested set, so they are units. A top-tier key that is not requested by the action could be delegated like any other unit; none exists in today's graphs.

### 2.4 Question 4: lookups of keys that are not units

The 3.17 million key states against 201,584 remain stage 4's job. A changes the plan in two ways:

- **The lookup term grows**, because a unit found elsewhere now costs a tier lookup. D8 is pulled forward for that. F3 alone removes the resolves but not the key states that each task run creates.
- **The profile changes.** Merging cut summaries, the largest item in the task builders' profiles, is gone. What remains is lookups, so F3 and route affinity address a larger share of the cost than before. Affinity also gains: with D8 the lower tiers are walked once per builder, so fewer builders per bucket means fewer walks.

If D8 is not enough, the next step is to let the task runs of one builder share one RecursiveComputer (fanout-design §4.4, "soft state"). That also removes the repeated key states of keys that are not units.

### 2.5 Storage exposure, and cut lists in `Initial`

**Exposure.** The storage review rates two fan-out items as real exposure at rest. This plan handles both:

| storage review | here | effect |
|---|---|---|
| Item 6, whole-input entries per unit: one tag per visited unit per input state | D1 | Removed. |
| Item 7, cut summaries | D2 | Removed. |
| Item 5, lease-coverage lists: the dependency structure between frontier keys and subgraph sizes | D6 | Reduced to what FO-2 asks for: the header of a deep entry holds its graphlet entry, its cut list, its next finer entry, entries of frontier keys, and B-tree children. The length of the list no longer shows how many keys lie between a key and its cut, only how many units are nearest below it. What remains (which unit entries lie below which) is the part the storage review calls inherent to leases. |
| FO-3, nesting bounded by height alone | D6 | The guard compares object heights and nothing else. |
| FO-4, FO-5, FO-6, FO-7 | D11 | No code in this plan sends a route hash or a fingerprint to the scheduler. Test P12 pins that for the remote runner, so that stage 4's route affinity cannot add it unnoticed. |

FO-2 is conditional on a lease argument: that entries of keys that are not units stay alive through the graphlets that nest them. That argument holds only for keys that are nested. Hoisted keys that are not units have their own entries, and D6 does not keep them alive. §2.2 states the price, and open question 2 asks whether it is accepted. D6 is therefore FO-2 with its condition answered "partly", not a proof that nothing is lost.

**Cut lists in `Initial` (FR-1).** Not in this plan, for three reasons:

- **It conflicts with D6.** D6 stops the cascade after expiry at the first unit whose deep entry hits. That works because a unit's deep lookup needs only content objects: the cut list under `DEEP_CUT` and the entry. A cut list inside `Initial` lives in an object that is merged and rewritten, so a deep entry above cannot refer to it under the content-only rule, and a reference to one version would not protect the next. A skipped unit whose initial entry expired would then have no cut list, and would miss and be recomputed, with everything above it. FR-1 needs either a way for storage to renew tags (open question 2) or acceptance of that cascade.
- **The gain is smaller than "one resolve per deep lookup"** for every tier but the top (E, from reading `deepLookingUpValueState.evaluate`). A deep hit resolves the cut list and the entry today. With FR-1 it resolves the initial entry and the entry: two resolves either way. What FR-1 saves is the 28,838 `NotFound` resolves of a cold build (C: perf-int §5.1), one resolve on each deep miss that falls through to the initial lookup (seven in the recorded edit), and three resolves for a top-tier key, which has several stop sets.
- **It changes the merge logic of `Initial`,** which F1 and F3 also changed on the integration tree. It belongs on the frontier branch with its own measurement, after open question 2 is decided.

## 3. What stays as it is

- Stages 0 and 1 (statistics, depth-first admission, stubs, compact key messages, interned type names).
- The coordinator, batches by route hash, the remote runner, `Action.fan_out`, `Result.needed_keys`, the escalating router and `BONANZA_PROTO_FANOUT`.
- The waiting state, the cycle detector fix and `ErrStalled`.
- The stored-results dumps and the demo deployment with several builders.

## 4. Implementation plan

Work on a new branch from `sstriker/20261211-proto-fanout`. Build and test with Bazel only, with the distdir of `claude/refgraph-tools`. Run `bazel test //...` and `bazel run @com_github_buildbarn_bb_storage//tools:reformat` after every step. Each step should be one commit.

1. **Merge the reviewed frontier branch** (`sstriker/20261211-frontier`, `74dda188`).
   - For `pkg/model/evaluation/frontier.go`, `pkg/model/evaluation/frontier_deep.go` and `pkg/model/analysis/frontier.go`, take the frontier branch's version whole. Almost everything the fan-out branch added to these files is removed by D1, D2 and D6, and step 5 adds back the little that is kept.
   - Adapt that version to stage 1's key state: `ks.keyMessage.isSet()` in place of `ks.keyMessageFetcher == nil`, and `cutsRead` where stage 1 put it.
   - Remove `MarkRequestedKey`, `isRequested`, `requestedKeyStopSets`, `WithWholeInputEntries`, `hasWholeInputEntries`, `wholeInputStopSet`, `summaryStopSets`, `computedCuts`, and the `nowholeinput` value of `BONANZA_PROTO_FRONTIER`.
   - Take the frontier branch's `TestRecursiveComputerCacheDeepEntriesStoredTags`.
   - The fan-out tests will not compile or pass until step 4. Keep them, and mark what is disabled in the commit message.
2. **Units.**
   - Add the tier `completion` (`TargetCompletion`) between `execution` and `top`, with one stop set equal to the execution tier's. Use the same five tier names, so that the `StopSet` is shared (`74dda18`).
   - A key is a unit if its type is in the frontier. It may be delegated only if its tier has deep entries (D5).
   - In the executor, set `evaluateLocally` on every requested key of every action, with or without `fan_out`. Remove the `!ks.isRequested` condition.
   - Outcomes stop at unit keys whenever a frontier is set (`recursive_computer.go:900`), except below failed units, as today.
3. **Schema.** In `cache.pr`: remove `CutSummary` and `HitDeep.cut_summaries`. Rename `covered_lookup_results` to `covered_deep_entries` and document it as in D6. Add `HitDeep.cut_keys_lookup_result_reference` and `HitDeep.finer_deep_entry_reference`. Regenerate with `reformat`.
4. **Lookup of delegated units** (`deepLookingUpValueState.evaluate`).
   - First pass of a unit the router delegates: try every stop set of its tier, as for any key. A hit completes the key.
   - If no stop set hits: resolve the initial entry and use it only if it holds `hit_value` (as today). Otherwise the key goes to the waiting state. It must not continue with the graphlet scope and must not be computed.
   - Cut keys that a deep lookup needs are ordinary dependencies. They may be delegated and may wait. The key is then blocked on a waiting key, which the cycle detector already allows.
   - `ResumeWaitingKey` is unchanged: the ordinary path, computing locally on a miss.
   - Remove the comments and the code that assume a whole-input entry (`fanout.go:15-30`, `:53-55`, `:138-141`).
5. **Lease coverage (D6).**
   - Remove `leaseReferences` from the value states and `uploadVariableDependenciesLookupResults`, `keepsLeaseReferences`, and the walk's gathering of lookup results.
   - Per unit and stop set, keep the reference of the deep entry that was written or hit, and the reference of the lookup result with its cut list (the frontier branch's `cuts` and `cutsRead`, plus two references).
   - `uploadDeepEntries` writes entries from fine to coarse. For each it gathers the references of D6 items 1 to 4 during the cut walk, sorts them by reference, removes duplicates and stores them with the existing `buildLookupResultReferences`.
   - The walk waits (`cutPending`) only for units whose entries it refers to. Keys that are not units no longer need to be uploaded first.
   - Add the constant `maximumCoveredDeepEntryHeight = 192` next to the frontier, with a comment that it shapes stored objects and is global. Skip a reference whose height exceeds it.
   - Metrics: a histogram of the heights of written deep entries, and `frontier_deep_entries_written_total{written="Uncovered"}`, counted once per skipped reference.
6. **Remove dead code**: `readCutSummary`, `buildCutSummaries`, `cutNeedsSummary`, the `keyMessage` variant of `cutKey`, the equal-stop-set case that exists only for summaries, and the metric `frontier_deep_entry_covered_lookup_results`.
7. **Tests** of §5. All must pass before step 8.
8. **Measure the lookup term** in the harness of `TestFanOutIdentity`, under `force` with batches of up to 64: key states created by all task RecursiveComputers, divided by the keys of the single build. Run the same measurement on the base commit. If the new ratio is more than 1.2 times the base's, do step 9. Otherwise step 9 is optional, and the `force` run of §6 decides.
9. **Unit memo (D8).**
   - A process-wide map in the evaluation package: build identity → key reference → result of a unit. The build identity is the hash of the action tag key and the references of the `DependenciesHashRecord`s of the overridden keys. A result holds the unit's `DependenciesHashRecord` reference, its graphlet lookup result reference, the stop set that hit or was written, the key references of that cut, and the references of its deep entries.
   - Written when a unit's deep entries have been written or hit. Read at the start of a unit's lookup, before any resolve. A memo hit yields the same value state as a deep hit, after the cut keys are evaluated (they hit the memo as well).
   - Any failure to read a referenced object is a memo miss, and the ordinary lookup follows.
   - Bounded: the two most recent build identities, dropped after ten minutes without use. On by default; `BONANZA_PROTO_FANOUT_MEMO=0` turns it off.
   - It is never stored and never enters a tag key. Test P7 checks that.
10. **Merge into the integration tree** on a new branch from `sstriker/20261211_perf_int`. In `initialValueState.evaluate`, keep the order "deep entries, then F3's `evaluateInitialLookup`" (perf-int §1).
11. **Run the gate** of §6 and record the numbers in `docs/proto-fanout.md` as a new section. Update its §4, §7.1, §7.4 and §8 to say what was replaced.

## 5. Tests that prove the principles

All in `pkg/model/evaluation`, on the harness of `recursive_computer_fanout_identity_test.go`. Extend the harness storage so that, for every stored tag, it records the reference the tag points to and the kind of its `LookupResult`. Call the kinds `hit_graphlet`, `hit_value`, `hit_deep` and `deep_cut_keys` *content results*, and `initial` and `missing_dependencies` *advice*.

| # | test | proves |
|---|---|---|
| P1 | `TestFanOutStoredTags`, extended: for every configuration it has today (cold single builder; units hit before; `force` with 2 and 4 evaluators and batches of 1 and 64), compare the set of tag keys **and**, for content results, the reference each tag points to. 0 missing, 0 extra, 0 different. | Stored entries do not depend on scheduling, on mode, or on which entries hit. This is stronger than today's test, which compares keys only and so passed while 34-38 objects differed. |
| P2 | `TestFanOutStoredTags/Modes`: the same comparison between no router, `collapsed` and `force`, and with the memo on and off. | Mode and builder-local state do not shape what is stored. |
| P3 | `TestFanOutStoredTags/Edit`: build state 1 cold; change one overridden value so that exactly one low-tier unit changes; build state 2 with a single builder and, from a copy of the same storage, with `force`. Compare the tags written by the second build, as in P1. Then assert the number of tag writes and resolves of the single-builder edit against values derived from the graph: writes for the changed keys and their ancestors' entries only. | Entries depend on content when most lookups hit. The edit costs what changed: no write and no extra resolve per visited unit. |
| P4 | `TestFanOutStoredTags/NoWholeInputEntries`: after a cold build, the number of `hit_deep` tags under the empty stop set equals the number of top-tier keys evaluated. | D1: only the top tier is keyed by all overridden values. |
| P5 | `TestFanOutStoredTags/RequestedKeys`: a build that requests a unit directly stores, for that unit, the same tags and references as a build that reaches it as a dependency. | D3: entries depend on key types, not on the request. This is the frontier branch's test, repeated through the executor's path for tasks. |
| P6 | `TestFanOutIdentity`, extended: keep mismatches 0 and missing 0. Add: collapsed against a single builder is 1.00 for evaluations, resolves **and tag writes**; and a single builder with fan-out code present resolves and writes exactly what the frontier branch's `TestRecursiveComputerCacheDeepEntries` expects (one resolve for identical inputs). | Collapsed mode and off cost nothing. |
| P7 | `TestFanOutNotInTagKey`, extended with the memo: `ActionTagKeyData` and every tag key are unchanged by `fan_out` and by the memo. | Scheduling data and soft state never enter a tag key. |
| P8 | `TestDeepEntryHeight`: a chain of N units of one tier, N = 10, 150, 300 and 1,000, each with one private key that is not a unit. Single builder and `force`. Assert: the build completes; the largest object height is at most 199; for N = 10 and 150 the uncovered counter is 0; heights and references are equal between the single builder and `force`. | Height is bounded on any graph and does not depend on mode. |
| P9 | `TestDeepEntryCoverage`, replacing the lease check of proto-fanout §1: after a no-op build, delete every object that is not reachable from a tag the build resolved or wrote. Then (a) an edit that changes one low unit recomputes exactly the changed keys, and the units whose deep entries all miss together with the keys between them and the nearest units below; no unit whose deep entry hits is recomputed. (b) Negative control, committed this time: with the references of D6 item 4 left out, more units are recomputed. | D6 keeps alive what it claims to, and the test states what it does not. |
| P10 | `TestFanOutDelegatedLookup`: (a) a delegated unit with a stale list of cut keys that names a key it no longer depends on; (b) a delegated unit without variable dependencies; (c) a delegated unit whose cut cannot be computed; (d) a source-tier unit under `force`. Each build completes with the tags of the single builder, and (d) creates no task for the source unit. | A and D5 do not depend on any entry existing. |
| P11 | The frontier branch's `TestRecursiveComputerCacheDeepEntriesStoredTags` passes unchanged. | The merge kept the review's fix. |
| P12 | `TestFanOutSchedulerVisibleData` (storage review FO-4, FO-5): the parts of a task action that the scheduler can read (platform public key, client certificate chain, nonce, additional data) are equal for two batches that differ only in their keys, and `stable_fingerprint` is empty. | No value derived from a key reaches the scheduler. |
| P13 | `TestDeepEntryHeaderShape` (storage review "FO-2 (shape)"): for every stored deep entry, the outgoing references are its graphlet entry, its cut list, its next finer entry, deep entries and cut lists of frontier keys, and B-tree children. No initial entry and no entry of a key that is not a unit. | The header exposes no more than D6 says. |

Also: `bazel test //...` passes; `//pkg/model/evaluation:evaluation_test` passes 10 runs in a row and 3 runs under the race detector; `reformat` leaves no diff.

## 6. Benchmark gate

**Workload and machine:** as perf-int §5. bb-storage `//cmd/bb_storage` on a fresh demo cluster, 4 cores, one storage replica, four shards, nothing else running, `readcost/profile_settle.sh`. Steps: cold, edit 1, edit 2, no-op.

**Variants, all measured in the same session on the same machine:**

| variant | what |
|---|---|
| **control** | The configuration of perf-int §7(d): the integration tree with `BONANZA_PROTO_FRONTIER=nowholeinput`, fan-out off, and `BONANZA_PROTO_C3=boundary BONANZA_PROTO_F3=1`. Build it from the integration tree's head on the day of the run (`7cc5752e` at the time of writing; §7(d) was measured at `48854ed7`). |
| **off** | The candidate (step 10's branch), fan-out unset, same C3 and F3 settings. |
| **collapsed** | The candidate with `BONANZA_PROTO_FANOUT=collapsed` and neither escalation variable set. |

Three runs per variant. Use the median for times and CPU. Counts must hold in every run.

**Thresholds, for off and for collapsed, on each of the four steps:**

| metric | threshold against the control |
|---|---|
| resolves (builder to frontend), total and on the critical path | at most control + 0.5%, and at most control + 50 where the control is below 10,000 |
| tag writes | the same rule |
| no-op | 1 resolve on the critical path, 0 actions |
| wall time | at most control × 1.05 + 1 s |
| CPU-seconds of the builder, of the frontend and of the shards, each separately | at most control × 1.05 + 1 CPU-s |
| actions | equal to the control |

**Additional thresholds:**

- *Collapsed against off:* resolves and tag writes equal on every step. Builder CPU within 3% + 1 CPU-s.
- *Against the recorded numbers of perf-int §7(d)* (one run each, on a machine about 23% slower than that of §5):

  | step | wall | CPU-s builder / frontend / shards | resolves | tag writes | actions |
  |---|---|---|---|---|---|
  | cold | 548 s | 355 / 310 / 353 | 432,879 | 471,112 | 2,016 |
  | edit 1 | 9 s | 11 / 8 / 9 | 23,994 | 412 | 2 |
  | edit 2 | 4 s | 8 / 4 / 5 | 23,991 | 411 | 2 |
  | no-op | 1 s | – | 1 | 0 | 0 |

  The candidate's counts are within 1% of these, plus the two resolves and two writes that D4 adds per `TargetCompletion` on a cold build. On the same machine, its times and CPU are at most these values × 1.05 + 1.
- *Against perf-int §5.1, "integration, all enabled"*, which predates fan-out (cold 401 s and 231 / 203 / 229 CPU-s): on the machine of §7(d), cold wall time and CPU of each process are at most the §5.1 value × 1.23 × 1.10. This check exists because the control still writes the covered lists that D6 removes. It guards against a control that is itself slower than the tree before fan-out.
- *Against the fan-out branch's default* (whole-input entries on), recorded, not gated: each edit shows 18,258 fewer resolves and 18,258 fewer tag writes, and a cold build 43,504 fewer of each.
- *Cold builder profile:* `uploadDeepEntries` in total is at most 5% of builder CPU (44% at the head, C: §8.2).
- *Deep entries on bb-storage:* the uncovered counter is 0, and the largest height of a written deep entry is at most 192.
- *Memory:* `TestRecursiveComputerKeyStateMemory` reports at most 521 B cold and 484 B warm per key, the head's values.

**The `force` run** (3 builders, 2 evaluators, batches of up to 64, as proto-fanout §7.3):

- the build completes;
- 0 mismatches against a single-builder run, on the keys on which two single-builder control runs agree, over all keys of the build, the execution phase included;
- the stored-results dumps show no key missing;
- the duplication factor is at most 1.05 (1.027 before);
- wall time is at most 5,750 s and the builders' CPU at most 7,300 CPU-s. That is 1.25 times the run that failed before the execution phase (4,600 s; 5,873 CPU-s), the margin being for the phase that run never reached. Exceeding either bound means step 9 is missing or not effective.

A failed threshold blocks the merge. It is not a reason to change a threshold.

## 7. Open questions

1. *(Answered by the coordinating session: the control of §6 is the configuration of perf-int §7(d).)* Remaining: should `Initial` hold the cut lists (FR-1)? It conflicts with D6 unless question 2 is answered with a way to renew tags (§2.5).
2. **Lease coverage is narrower than F6 §4.4** (D6): initial entries and lookup chains of skipped keys are not kept alive, because they are not functions of content and a reference to one version does not protect the next. The cost is recomputing a unit and the keys down to the nearest units below it, after expiry, when all of its deep entries miss. Is that acceptable, or should storage get a way to renew a set of tags (F6's question 2 to the maintainer)?
3. **Graphs with chains of same-tier units beyond the guard** get partial coverage. A design with log height and exact coverage costs as much as flat lists. Is partial coverage acceptable for such graphs, or should entries flatten a bounded window of levels, which divides the height by the window at a cost that grows with it?
4. **Memory of high tasks and of the coordinator.** They hold a stub per unit that an edit walk visits below them. At 10^7 keys and above this needs stage 1's stubs at the designed size, and narrowing evaluated locally (F6 §4.6), which removes most source keys. Should the root be delegated to an evaluator, so that the coordinator holds only the table?
5. **Source-tier units are not delegated** (D5). Fetches are deduplicated by the scheduler; narrowing and extraction may be computed by several tasks. Is that acceptable until F6 §4.6 is built?
6. **Stale lists of cut keys** now also drive the first lookup of every delegated unit, so a stale list can create a task for a key nobody needs. This is bounded by the staleness of the lists, and is fanout-design's "stale dependency lists" risk in one more place.
7. **The memo is builder-local soft state**, like F3. Is that acceptable under "stateless", given that losing it costs speed only?
8. **Nondeterministic keys** (4,348 of 201,584 between two single-builder runs) are not addressed here. The identity check still needs a control run.

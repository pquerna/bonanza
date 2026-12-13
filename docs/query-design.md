# Query design: efficient, fanned out, streamed (2026-12-12)

Design document. Docs only: nothing in this branch changes code. Base: `sstriker/20261211-proto-fanout` (`6c614db`). It builds on `docs/fanout-design-review.md` (branch `sstriker/20261212-fanout-design-review`) and uses its decisions D1 to D12 by number.

What was read: `pkg/model/analysis/query_result.go`, `query_expansion.go`, `query_targets.go`, `target_direct_dependencies.go`, `frontier.go`; `pkg/model/evaluation/fanout.go`, `environment.go` and the unblocking code of `recursive_computer.go`; `evaluation.pr`, `analysis.pr`, `remoteexecution.proto`; `pkg/bazelclient/commands/query/do_query.go` and `commands/build/evaluation.go`; `docs/proto-fanout.md`; the fan-out review; and the query language reference in Bazel's source at tag 9.0.0 (`site/en/query/language.md`; `bazel.build` itself is not reachable from this session).

Nothing was built or run. Each claim is marked **C** (confirmed by reading the code or a number in the documents above) or **E** (my estimate or argument). Every E that the plan depends on has a gate in §9.

**Revision 2** takes in the user's answers to open questions 4, 5, 7 and 9, and a check of question 2 against Bazel's documentation. What changed: closure keys read `Target` and no longer `TargetDirectDependencies` (§4.1); a section on what builds and queries share, with tag counts (§4.7); cycles are tolerated, as in Bazel (§4.8); a gate for making `QueryTargets` chunks units (§5.4); and a smaller streaming design, for unordered output only (§6).

**Revision 3** takes in the measurements (`docs/query-measurements.md`, branch `sstriker/20261212-query-measurements`, `ace4972`). They change the recommendation:

- What a warm or edited query costs is **two tag resolutions per key reached**, over the whole graph. It is not the restarts of the search, which the first two versions aimed at.
- So the first step is now to reach fewer keys: **one table of dependencies per package**, read by the existing search, in place of two keys per target (§4.0). On bb-storage this should remove a little over half of the keys a query reaches (E; gate in step 1).
- **Closure nodes, the `closure` tier and the reverse index are no longer the first steps.** On bb-storage they would add keys to validate. They stay in the document as the option for large trees, behind the scale gate (QD22).
- Cold queries are bound by external repositories, and streaming gains little on this workload. Both are lower in the plan.

§2.3 holds the numbers, §2.4 what they mean for each part of the design, and §9 the new plan with thresholds as numbers.

**Revision 4** records the user's answers to all remaining questions (§11). The one change of design is in streaming: finished parts are listed inline in events, and no snapshot object is written (§6.3). `--keep_going` is designed in `docs/query-keep-going.md`.

## 1. The four questions, in short

| question | answer |
|---|---|
| Does Bonanza support query? | **Yes, partly.** `bazel query` works, with `--output=label`, `label_kind`, `build` and `package`, and `--[no]implicit_deps`. Target patterns, set operations, `deps`, `rdeps`, `kind`, `filter`, `attr`, `labels`, `tests`, `some`, `siblings`, `visible` and a few internal operators (`tag`, `rules`, `executables`, `packages`) are evaluated. `somepath`, `allpaths`, `same_pkg_direct_rdeps`, `buildfiles` and `loadfiles` parse but return "not supported yet". There is no `--order_output`, no proto, XML or graph output, and no `cquery` or `aquery` (C). |
| Is it efficient? | **Repeats yes, anything else no.** The same query on the same tree takes 0.3 s (one tag resolution). After a one-line `BUILD` edit, or for a new query on a warm tree, `deps(//cmd/bb_storage)` takes 4.5 to 5 s: it looks up 15,600 keys at two resolutions each, and 10,110 of those are the two keys per target (`Target`, `TargetDirectDependencies`). Cold it takes 131 s, of which query evaluation is about 2 s; the rest is external repositories (§2.3). |
| Can it use fan-out the same way? | **Yes, and without anything new for the first steps.** `Package` and `CompiledBzlFile` are already units. On bb-storage it would not help: a cold query is bound by the worker and the fetcher, and the builder is 27% busy. A `closure` tier of per-target units is designed (§4.1 to §4.3, §5) and is built only if a large tree needs it. |
| Can it stream results? | **Not today; yes with a small protocol addition.** The client waits for the whole `QueryResult` and then reads the result B-tree from storage. With `--order_output=no`, the builder lists the finished pieces of the result in its execution events, and the client prints them as they arrive. Ordered output is not streamed (the user's decision). The cached value is unchanged (§6). |

## 2. Current state

### 2.1 How a query is evaluated (C)

- The client requests one key, `QueryResult{query, include_implicit_deps, definition_detail}`. It is in the `top` tier of the frontier, so it has five deep entries, including the whole-build entry.
- `QueryResult` requests `QueryExpansion` for the canonical query. `QueryExpansion` yields a sorted B-tree of labels, and requests one `QueryExpansion` key per operand.
- `QueryResult` then requests `QueryTargets{chunk reference, detail}` for each child object of the label B-tree, and joins the results into a B-tree of `QueryTarget` messages.
- The client waits for the action to complete, finds the value in the outcomes, and prints while reading the B-tree from storage (`printQueryResult`).

### 2.2 Costs by kind of expression

| expression | how it is evaluated | cost |
|---|---|---|
| Target patterns, `a + b`, `a - b`, `a ^ b` | `expandQuerySet`, `expandQuerySetOperation`: B-tree merges that skip identical subtrees | Good. Memory is bounded. One key per operand. |
| `kind`, `filter`, `attr`, `tag`, `rules`, `executables`, `packages` over a recursive pattern | `expandQueryPerPackage`: one `QueryExpansion` key per subpackage | Good. An edit to one package recomputes one key and the merges above it. |
| The same over another operand; `some`, `siblings`, `visible` | `expandQueryStreaming`: batches of 1,000 labels | Good. Memory is bounded. |
| `deps(x)`, `deps(x, n)` | `queryDeps`: a breadth-first search in one key. Each level requests `TargetDirectDependencies` for its labels and returns `ErrMissingDependency` | See below. |
| `rdeps(u, x)`, `rdeps(u, x, n)` | `queryDeps` over `u`, then a second pass over the whole closure, then an in-memory reverse map | The cost of `deps(u)`, plus one more pass, plus memory for every edge. |
| `labels(attr, x)` | all of `x` in memory | Bounded by `x`. |

Why `deps` is inefficient:

1. **Restarts.** A blocked key is run again only when all the keys it waits for are done (C: `blockedCount`, `recursive_computer.go:427-438`, `:517-521`). `queryDeps` therefore restarts once per level of the graph. Each run starts at level 0 and decodes the label lists of every level again. With D levels and N targets this is up to D × N list reads and label parses in one key (C for the mechanism; M2 gives D and N).
2. **No parallelism across levels.** The keys of level d+1 are requested only after all of level d are done.
3. **No reuse between closures.** `QueryExpansion(deps(x))` is cached for exactly that expression. `deps(y)`, `deps(x, 2)` or `rdeps(x, z)` walk the same targets again. They do reuse the `TargetDirectDependencies` keys, but each of those is a key lookup.
4. **A new query on an unchanged tree costs lookups per target.** `QueryResult` for a new expression misses all five deep entries, because the key differs. `TargetDirectDependencies` and `Target` are not units, so each is validated by its own lookup. On the builds measured in the fan-out review, a key costs about 2.1 resolves and 2.3 tag writes cold (C: 432,879 resolves and 471,112 tag writes for 201,584 keys). For N targets I expect about 2 resolves per `TargetDirectDependencies` and `Target` key that is not nested in a parent's graphlet (E; M4).
5. **Memory.** The closure is a Go map of labels, then sorted. This is O(N) in the builder.

The same query on the same tree is cheap: one resolve of the whole-build entry (C by key type; M3 confirms).

### 2.3 Measurements

From `docs/query-measurements.md` (`ace4972`): demo cluster on one machine with 4 vCPU, bb-storage `e96be66`, Bonanza at `6c614db`. Cold runs repeat within about 10%.

Queries as measured. `//...` does not load on bb-storage, so the measuring session used U = `//pkg/... + //internal/... + //cmd/...` without the container targets, with `--noimplicit_deps`.

- Q1 `deps(//cmd/bb_storage)`
- Q2 `rdeps(U, //pkg/blobstore:blobstore)`
- Q3 `kind(go_library, deps(//cmd/bb_storage))`
- Q4 `deps(//cmd/bb_storage, 2)`
- QU `deps(U)`
- "new query": the same query with `- //doc/...` added to an inner pattern, after a warm-up. The results are equal, the outer keys are new.
- "edit": `tags = ["qm-edit"]` added to `//pkg/util:util`, which almost everything depends on.

| # | measurement | value |
|---|---|---|
| M1 | Q1 cold | 131.1 s (second run 128.5). CPU-s: builder 41.3, frontend 52.1, shards 52.1, worker 127.3. 18,468 keys, 39,574 resolves, 41,904 tag writes (2.27 per key). `QueryExpansion`, `Target` and `TargetDirectDependencies` together about 2.3 s in their functions. Peak heap: not measured. |
| M2 | Q1's graph | N = 5,055 labels. 20 restarts of the `deps` key, so about 20 levels. `QueryExpansion` at most 1.6 s in its function per query, restarts included. N' (targets with dependencies) and E (edges): not measured. Of the 5,055, 764 are `go_library`. |
| M3 | Q1 again | 0.33 s, 1 resolve, 1 key. The same for every query (0.25 to 0.42 s). |
| M4 | New query, warm tree | Q1: 4.53 s, 15,597 keys, 31,200 resolves, 33 function calls. Q4: 0.54 s, 1,060 keys, 2,125 resolves. QU: 6.52 s, 22,544 keys, 45,093 resolves. Q3: 3.67 s, 15,566 keys. Builder profile: 44% tag resolution (35% of all builder CPU is ed25519 verification inside it), 27% key lookups, 7 to 15% `QueryExpansion`. About 0.25 to 0.3 ms of builder CPU per key, and as much again in the frontend and in the shards. Split (derived): 5,055 `Target` + 5,055 `TargetDirectDependencies` = 10,110 keys; everything else 5,487. |
| M5 | Q1 after the edit | 4.99 s, 15,841 keys, 138 function calls, 31,975 resolves, 159 tag writes. QU: 7.69 s, 22,791 keys, 148 calls, 45,900 resolves, 175 tag writes. The edit changed a tag, not a dependency. |
| M6 | Q2 | Cold 168.7 s, 25,516 keys, 54,045 resolves, 56,835 tag writes. Edit 8.33 s. New query 5.57 s, 22,483 keys. Its 79 results cost what QU's 7,998 cost. Peak heap: not measured. |
| M7 | Output | The first line arrives within 0.08 s of the end in every run. Printing 8,000 labels takes under 0.1 s. `--output=build` and `label_kind`, and the share of wall time after the expansion is done: not measured. |
| M8 | Query and build | Q1 after a build of `//cmd/bb_storage`: 8.6 s, 11,752 function calls, 31,923 resolves, 11,922 tag writes. It computed all 5,055 `TargetDirectDependencies`, 237 `Target` and 102 `Package` (other `select()` branches). The build after Q1: 269.8 s against 392.1 s cold. |
| M9 | Build control | `//cmd/bb_storage` cold: 392.1 s, 201,584 keys, 434,114 resolves, 470,499 tag writes; CPU-s 225.6 / 218.9 / 258.7. After the edit: 8.05 s, 22,771 keys, 46,141 resolves, 312 tag writes. No-op: 0.28 s, 1 resolve. |

Other findings used below:

- Cold `deps(U)`: 26% of builder CPU is fetching and recompressing archives, 4.1% `Package`, 1.1% `QueryExpansion`, 0.6% `TargetDirectDependencies`. The builder is 27% busy. Repository rules on the worker wait 3,558 s in total.
- `include_implicit_deps` is part of the `TargetDirectDependencies` key. After `deps(U)` without implicit dependencies, Q1 with them ran 12,274 function calls and took 7.7 s.
- A query has no `--keep_going`: one package that fails to load fails the query. Failures are not stored, so a failing query is evaluated again every time (1.6 to 5.6 s warm).

### 2.4 What the measurements say about the design

| part of the design | assumption in revisions 1 and 2 | measured | consequence |
|---|---|---|---|
| Restarts of `deps` | The main inefficiency (§2.2 item 1) | 20 restarts cost at most 1.6 s of 131 s cold, and 7 to 15% of builder CPU warm | Not the first target. They cost latency (one wait per level), not much CPU, at this size. They grow as depth × size, so they matter on large trees. |
| Lookups per target | "About 2 resolves per key" (item 4) | Confirmed: 2.0 per key. 10,110 of 15,597 keys of a warm Q1 are the two keys per target, whose functions take 0.17 ms each. A lookup costs more than computing them. | **The first target.** Stop having keys per target on the query path. |
| The lower tiers | "About 33,000 resolves" for a build (review) | 5,487 keys for Q1: source trees 3,182, packages 948, the rest repositories and `.bzl` files | They are what remains after the first step, and are shared with builds. This design does not reduce them; F1, F3 and D8 of the fan-out work do. Verifying signatures is a third of builder CPU in these runs, which is a cost of the storage layer per lookup. |
| Closure keys per target (C1) | Fewer reads | They would replace 10,110 keys by N' closure keys, and each `TargetClosure` is one more key to validate | On bb-storage, per-package tables reach fewer keys than closure keys do. Nodes pay only where the tier or a large tree makes them pay. |
| The `closure` tier (C2) | A new query costs only the lower tiers | For an edit low in the graph, as measured, almost every closure entry above it misses, since its cut holds the edited package. Each then costs 4 resolves and a tag write where an ordinary key costs 2. | The tier wins for new queries and for edits that few targets depend on, and loses for edits low in the graph. Not worth a change of every tag key on this evidence. |
| Cold cost | Loading packages | External repositories. Query evaluation is under 3% of builder CPU | No step of this design can move cold time much. Cold gates are "no worse". |
| Fan-out | Useful for cold queries | The builder is 27% busy cold, and one machine is saturated warm by lookups | Fan-out of builders does not help queries here. It matters for memory on large trees only. |
| Streaming | Shortens the wait | First output = wall time, but warm that is 0.3 to 8 s, and cold nothing can be printed before the repositories exist | Lower priority. After step 1 a warm query is about 2 s (E). |
| What a build shares | Loading tier | Confirmed: a query after a build recomputed every `TargetDirectDependencies` and only 237 targets and 102 packages; a query first saves the build 122 s | With tables, a query after a build computes one table per package and loads the 102 packages of other branches. |

## 3. Options for `deps` and `rdeps`

| option | what | cold cost | new query, same tree | edit | verdict |
|---|---|---|---|---|---|
| **A. Keep the search, fix the restarts** | Per level, request everything known; or one key per level | D restarts stay unless the search moves into keys. No reuse between closures. | 2 resolves per target | per target | Rejected: it treats item 1 of §2.2 only. |
| **B. Materialised closures** | `TargetClosure(label)` yields the sorted B-tree of every label in its closure. `deps(S)` is a merge of B-trees. | The sum of all closure sizes. The fan-out review rejected the same shape for lease lists: closures average 14,057 keys for configured targets, so tens of millions of labels for 25,000 targets, and merging overlapping sets touches most nodes (C: review §2.2). | Best: O(result) reads, sorted, no memory. | Every ancestor's closure is merged again. | Rejected as the general mechanism. Kept for small graphs (the load graph of `.bzl` files, §4.6). No depth limit, no paths. |
| **C. Closure nodes (a Merkle DAG)** | `TargetClosure(label)` yields a reference to a node object: the target's direct dependencies, each with a reference to the dependency's node. A walk reads objects, not keys. | O(N + E), each target once, in parallel. | One object read per target with dependencies; no tags. But each closure key is validated: 2 resolves, unless the tier or the memo skips it. | One cheap key per ancestor. | **Kept for large trees** (QD22), with a height guard (§4.2). Built on the tables of option D. |
| **D. Edge tables per package** | `PackageDependencies(package)` yields every target's direct dependencies. The existing search reads tables. | O(packages) keys. | 2 resolves per package, where today there are 4 per target. Restarts stay: one per level. | One key per edited package. | **Chosen as the first step in revision 3** (§4.0). Revisions 1 and 2 rejected it because the search keeps its restarts. The measurements show those are cheap at this size, and that keys reached are the cost. |

Two ways to key C:

| | C1: ordinary keys | C2: units of a new tier (chosen) |
|---|---|---|
| Lookup of a closure that exists | Through the initial entry and the dependency values: every closure key below is validated, 2 resolves each | Through the tier's deep entry: its cut keys (the packages below) and 2 resolves |
| New query on a warm tree | about 2 × N' resolves | the lower tiers, as any edit build, plus 2 resolves per operand chunk (§4.3) |
| Stored | initial entry and graphlet per key | the same, plus a cut list and a deep entry per unit |
| Fan-out | evaluated by whoever needs it | delegatable like any unit with deep entries |

Revision 3: neither is built first. Option D is (§4.0). C1 and C2 follow only if the scale gate asks for them (§9, step 7).

## 4. Recommended design: efficiency

### 4.0 First: one table of dependencies per package (revision 3)

```
message PackageDependencies {
  message Key   { string package = 1; }
  message Value { repeated TargetDependenciesList targets = 1; }   // B-tree by target name
}

message TargetDependencies {
  string target_name = 1;
  repeated string explicit_dependencies = 2;   // canonical labels, sorted
  repeated string implicit_dependencies = 3;   // those not in the field above
  repeated UnresolvedDependency unresolved_dependencies = 4;   // label text and message, sorted
}
```

- **Computed from** `Package(package)` and the rule definitions of the rules it uses, with the code of `TargetDirectDependencies`. One function call per package.
- **Both kinds of dependencies in one value.** Computing an edge does not load the package it points to, so including implicit edges cannot fail where a query without them would succeed. Switching `--[no]implicit_deps` then computes nothing again (measured today: 12,274 function calls).
- **A label that cannot be made canonical does not fail the table.** An attribute may hold a label into a repository that does not exist. Today that fails the computation of the target's dependencies. In a table it would fail every target of the package, so it is recorded per target as an unresolved dependency. The search fails when it reaches such a target, as today, unless `--keep_going` is set (`docs/query-keep-going.md` §4.4).
- **The search stays** (`queryDeps`), reading tables: for the labels of a level it requests the tables of their packages. It still restarts once per level. It keeps its set of seen labels, so cycles between targets are tolerated as today, and as Bazel does (§4.8). Nothing is added to the evaluation environment.
- **Per-target keys leave the query path altogether.** `kind`, `attr`, `tag`, `rules`, `labels`, `visible` and `QueryTargets` read the definition of a target from the `Package` value, grouped by package, and no longer request `Target` per label. `Target` and `TargetDirectDependencies` remain for builds and for other callers.
- **`rdeps(u, x)`** does one search over the tables of the closure of u and inverts in memory, as today without its second pass.
- **Granularity.** A key that read one target from a package now depends on the whole `Package` value. An edit to another target of that package recomputes it. These keys are cheap (0.17 ms per target today), and their values usually do not change, so the keys above them still hit.

Expected on bb-storage (E; gate in step 1):

| | today | with tables |
|---|---|---|
| Q1, new query or edit: keys reached | 15,597 | about 6,500 (5,487 + 948 tables) |
| Resolves | 31,200 | about 13,000 |
| Wall | 4.5 to 5 s | about 2 s |
| QU, new query: keys reached | 22,544 | about 7,700 (6,548 + 1,177 tables) |
| Q1 after a build: function calls | 11,752 | about 1,300 (948 tables, 102 packages, their targets) |
| Tags per target written by a query | 4 | 0; 2 per package |

What this does not solve, and closure nodes would: the search runs in one key, holds its result in memory, and decodes again on every restart. That is depth × size, and it is the reason §4.1 to §4.4 stay in the document for large trees.

**§4.1 to §4.4 describe closure nodes and the `closure` tier. Since revision 3 they are built only if the scale gate asks for them (QD22).** Where they say a closure key reads `Target`, read: the table of §4.0.

### 4.1 Keys and objects

```
message TargetClosure {
  message Key   { string label = 1; bool include_implicit_deps = 2; }
  message Value { DecodableReference node_reference = 1; }   // TargetClosureNode
}

// The closure of a set of targets, given as an object of a B-tree of
// labels. Keyed like QueryTargets.
message TargetSetClosure {
  message Key   { DecodableReference target_labels_reference = 1; bool include_implicit_deps = 2; }
  message Value { DecodableReference node_reference = 1; }
}

message TargetClosureNode {
  repeated TargetClosureEdgeList edges = 1;   // B-tree, sorted by label
  bool is_set = 2;                            // set nodes do not count as a level
}

message TargetClosureEdge {
  string label = 1;                            // unset for the child chunks of a set node
  oneof child {
    Empty leaf = 2;                            // the target has no dependencies
    DecodableReference node_reference = 3;     // the target's node
    Empty cut = 4;                             // the node exists, but is too high to refer to
  }
}
```

- `TargetClosure(t)` requests `Target(t)`, the key that builds read as well, and derives the direct dependencies from the definition with the code `TargetDirectDependencies` uses today. For each dependency d it requests `Target(d)`. If d's kind has no dependencies by definition (a source file), the edge is `leaf` and d gets no closure key. Otherwise it requests `TargetClosure(d)`; a target that turns out to have no dependencies yields a value without a node, and the edge is `leaf` as well. All requests are made in two runs at most.
- `TargetDirectDependencies` is no longer requested on this path. It remains for the fallback of §4.8.
- `TargetSetClosure(chunk)` requests `TargetClosure` for the labels in the chunk and `TargetSetClosure` for its child objects. The chunks come from the label B-trees that `QueryExpansion` already builds. Those are split by content, so the same set of labels gives the same chunks whatever expression produced it.
- **Height guard.** An edge refers to a child's node only if that node's height is at most `maximumClosureNodeHeight = 64`. Otherwise the edge is `cut`. The height of an object is a function of its content, so the guard is too. The constant shapes stored values and is global, like D6's 192. Its value is provisional until a deeper repository is measured (QD20). Node heights then stay below about 68 on any graph (E: 64, plus B-tree levels for wide targets and sets), which leaves D6's entries room (§5.2).
- **Cycles.** A cycle between targets becomes a cycle between `TargetClosure` keys, which the evaluator fails. Queries must not fail on it. §4.8 says how the walk continues.

### 4.2 The walk

One function, `walkTargetClosure(roots, maximumDepth, visit)`, used by every operator below:

- Level by level, from the root nodes. It removes labels it has seen before it reads their nodes (edges carry labels), so each node is read once.
- It reads the nodes of a level concurrently, with a bound. These are object reads through the readers the analysis functions already have. They are not key requests, so they cause no restart and create no key state.
- `cut` edges are collected. When the walk can go no further, it requests `TargetClosure` for all of them at once and returns `ErrMissingDependency`. That is one restart per 64 levels of depth, and none on bb-storage if its graph is as deep as its configured targets (59, C: review §2.2; M2 confirms).
- `deps(S)`: the walk from `TargetSetClosure` of the chunks of S. `deps(S, n)`: the same, stopped after n levels. Set nodes do not count as levels.
- The result is collected in memory and sorted, as today. Memory stays O(result). §9 question 6 covers very large results.

What this gives for `deps(x)`: O(N + E) work when cold, each target computed once and in parallel; N' object reads and no tag operations when the closure exists; and a different expression over the same targets (`deps(x, 2)`, `deps(x) - y`, `rdeps`) reads the same nodes.

### 4.3 The `closure` tier (C2)

```
{ Name: "closure",
  DeepStopSets: {{"source", "repo", "loading"}},
  KeyTypes: {"TargetClosure.Key", "TargetSetClosure.Key"} }
```

placed between `loading` and `analysis`. The stop set equals that of the `analysis` tier, so both share a `StopSet`. A closure unit is to the target graph what `ConfiguredTarget` is to the configured graph.

- **Lookup.** A closure unit that exists is found by reading its cut list, evaluating the cut keys (the `Package` and `CompiledBzlFile` units below it) and resolving one entry. No closure key below it is visited. A query over a new expression then costs: the lower tiers, which every build after an edit pays as well (about 33,000 resolves on bb-storage without F1, E from the review §2.1), plus 2 resolves per root chunk, plus the walk's object reads.
- **Edits.** An edit to a source file that leaves every `Package` value unchanged leaves every closure entry valid: the root's entry hits. A `BUILD` edit makes the entries of the edited targets' ancestors miss. Each of those is recomputed from its children's values, which hit. Cost: one small key per ancestor.
- **Top tier.** `QueryResult` keeps its five stop sets. For its finest one, closure units are cut keys (E: by the rule of `Frontier.stopsAt`, because the closure tier's stop set does not contain it). A `QueryResult` whose closure roots are unchanged then hits without the walk. This must be confirmed by a test (T5).
- **Same tree, same builder.** D8's memo is keyed by the build identity, which two queries on one tree share. With it, a second query on a builder that has seen the tree needs no resolve for the lower tiers (E; gate in step 8). This is soft state, and it is what the design relies on (QD19). If the gate fails with the memo, `TargetSetClosure` gets a whole-input entry: one tag per root chunk per state of the inputs.
- **Cost of the tier.** Per target with dependencies: a cut list and a deep entry, in addition to the initial entry and the graphlet. That is about 2 more tag writes per unit, and a cut list as long as the packages in its closure. The `analysis` tier pays the same per configured target today. Step 8's gate bounds it.
- **The frontier hash changes**, because it is part of `ActionTagKeyData` (C: comment in `frontier.go`). Every tag key changes once, so the first build after the rollout is cold. The fan-out follow-up changes the frontier as well (D4). Both land together (QD18).
- **Builds are not affected otherwise.** `BuildResult` expands its target expression through `QueryExpansion` (C: `build_result.go`, `allQueryLabels`), so a build depends on closure keys only if its expression uses `deps()` or another graph operator. The build gate requires equal counts (§9).

### 4.4 `rdeps`

Revision 3: `rdeps` first runs on the tables (§4.0). The measurements show its cost is validation, the same as `deps(u)`, and not the inversion, so the index below is built only if the inversion shows up after step 1 (§9, step 4).

- **By walk.** `rdeps(u, x)` walks the closure of u once and computes, bottom-up with a memo, which nodes reach x. With a depth limit it builds the reverse map of the walked part, as today. This removes the second pass and all restarts. It still reads every node of the universe.
- **A reverse index.** `TargetReverseDependencies{closure node reference, include_implicit_deps}` yields a B-tree from label to the labels that depend on it directly, for the whole closure below that node. It is keyed by the reference of the universe's root node, which is content: two expressions with the same universe share it, and so do all users of that tree. It is built by one walk and a sort. `rdeps(u, x, n)` then reads only the entries it visits: O(result × log N) object reads.
  - It is an ordinary key, not a unit. Its only dependencies are the encoders, because a node reference determines everything below it.
  - After an edit that changes the universe's closure it is built again in full. The B-tree is split by content, so unchanged ranges are stored once.
- **Not chosen now: summaries in nodes.** A fixed-size Bloom filter of the labels below each node would let the walk skip parts of the universe that cannot reach x. It needs no extra key, but it saturates for large closures, and it is part of every node, so changing it later recomputes the tier. The index gives exact answers for the common case (`rdeps(//..., x)` repeated on one tree). Summaries stay an option if the gate of step 4 fails.

### 4.5 What queries, builds and users share

| produced by | reused by |
|---|---|
| `Package`, `CompiledBzlFile` (loading) | every query and every build; already so today |
| `TargetClosure(t)` | every `deps`, `rdeps`, `somepath`, `allpaths` whose operands reach t, for any user with the same package contents |
| `TargetSetClosure(chunk)` | every expression whose operand has that chunk of labels |
| `TargetReverseDependencies(node)` | every `rdeps` and `allpaths` over a universe with that closure |
| `QueryExpansion(deps(S))` | the same subexpression in any query (as today) |
| A build's `ConfiguredTarget` units | not the closure: the target graph before configuration is another graph. §4.7 lists what builds and queries share. |

### 4.6 The missing operators

| operator | with the design | step |
|---|---|---|
| `allpaths(a, b)` | Equal to `rdeps(deps(a), b)`: the nodes below a that reach b. One walk, or the index over the closure of a. | 4 |
| `somepath(a, b)` | A breadth-first walk from a that stops at b. The path must be a function of content, so that the value can be cached: the shortest path, ties broken by label. Its natural output order is path order, which needs `--order_output` (§6.4). Until then it prints in label order. | 4 |
| `same_pkg_direct_rdeps(x)` | Needs no closure. Per package: the `TargetDirectDependencies` of the package's targets, restricted to the package. A per-package key, like the per-package filters. | 5 |
| `loadfiles(x)` | The `.bzl` files loaded, directly or not, by the `BUILD` files of the packages of x. Load graphs are small and have no cycles, so option B fits: `BzlFileTransitiveLoads(label)` yields a sorted list, merged per package. Needs the load labels of a file from an existing key or a small new one (E: not checked which key exposes them). | 5 |
| `buildfiles(x)` | The `BUILD` files of the packages of x, plus `loadfiles(x)`, plus the `BUILD` files of the packages of those `.bzl` files. | 5 |

### 4.7 What builds and queries share (question 5)

**Are the tags different for a build and for a query?** No, for every key both use. A tag key is derived from the key, the frontier hash and the values it depends on. None of these knows whether a build or a query asked. A key that both need is stored once and found by both.

Which keys each uses (C: call sites of the getters):

| key | build | query | tags per key (E) |
|---|---|---|---|
| Source and repo tiers (`SourceTree`, `FilesInPackage`, `PackagesAtAndBelow`, ...) | reads, writes | reads, writes | shared |
| `Package`, `CompiledBzlFile` (loading units) | reads, writes | reads, writes | 4 per package or file, shared |
| `Target(t)` | reads, writes (`ConfiguredTarget`, `VisibleTarget`, transitions, toolchains) | today: reads, writes (`kind`, `attr`, `label_kind` and `build` output). Revision 3: never; queries read the `Package` value | 2 per target |
| `QueryExpansion` of target patterns, `PackageTargets` | reads, writes (`BuildResult` expands its targets with it) | reads, writes | shared |
| `VisibleTarget`, `ConfiguredTarget`, `TargetProvider`, `ResolvedToolchains`, the execution tier | reads, writes | never | build only |
| `TargetDirectDependencies(t)` | never | today: every `deps` and `rdeps`. Revision 3: never | 2 per target, query only |
| `PackageDependencies(p)` (revision 3) | never | reads, writes | 2 per package, query only |
| `TargetClosure(t)`, `TargetSetClosure`, node objects, `TargetReverseDependencies` | never | reads, writes | 4 per target with dependencies with the tier, 2 without it; query only |
| `QueryResult`, `QueryTargets` | never | reads, writes | query only |

The tag counts are estimates: an ordinary key stores an initial entry and a graphlet, and a unit adds a cut list and a deep entry. They follow from the 2.3 tag writes per key of the measured cold build. M1 and M8 replace them.

**Tags written per target**, counting only the keys that exist once per target before configuration. A build also writes its configured keys in every row, and they are the same in all of them. Ordinary keys are measured at 2.27 tags per key (M1); the table uses 2.

| | today (measured shape) | revision 3: tables (§4.0) | with closure nodes, no tier | with the tier |
|---|---|---|---|---|
| build only | 2 (`Target`) | 2 | 2 | 2 |
| query only (`deps`) | 4 (`Target`, `TargetDirectDependencies`) | 0, and 2 per package | 2 per target with dependencies, and 2 per package | 4 per target with dependencies, and 2 per package |
| build, then query | the query adds 2 (measured: 11,922 tags, 5,055 `TargetDirectDependencies` computed) | adds 0, and 2 per package | adds 2 | adds 4 |
| query, then build | the build adds 2 (`Target`; today the query has written it) | adds 2 | adds 2 | adds 2 |

- With tables, a query writes nothing per target. It shares `Package` with builds, which is where the cost is: a query first saves the build 122 s (M8), and that does not change.
- "Query, then build" gets 2 where today it gets 0: the query no longer writes `Target` for the build to find. Computing a `Target` takes 0.17 ms and its package is shared, so this costs the build nothing measurable. The build gate checks it.
- Revision 2 made closure keys read `Target` to share its tags with builds. The measurements show that looking a `Target` up costs more than it saves, so revision 3 reads the package (QD21 replaces QD15).

**Can a build reuse the query's closure nodes?** Not for its results. The graph a build analyses is not contained in the closure and does not contain it:

- A build follows one branch of each `select()`. The closure holds all of them.
- A build adds edges that no attribute names: resolved toolchains, execution platforms, aspects, and targets reached through transitions.

A build could use a closure node as a hint for which packages to load early. That is scheduling only and stores nothing new. It is not designed here.

**Can a query reuse what a build stored?** Yes, and it is most of a query's cost:

- Every package the build loaded, and through it every `Target`. A query after a build runs no Starlark for those packages.
- The lower tiers' entries. On the same builder, D8's memo also removes their validation.
- Not the `ConfiguredTarget` values: they hold one configuration's dependencies, and only for targets that were built.

**Can closure nodes be derived from objects a build stores, with no new keys?** The inputs can, and with this revision they are: `Target`, and behind it `Package`. The node itself cannot be stored for free. It refers to the nodes of its dependencies, so it must be an object with a key of its own. Two ways to avoid that were considered:

- *Direct dependencies inside the `Target` or `Package` value.* It would save the derivation, not the closure key, and it would change a value every build reads.
- *One closure key per package.* Packages may depend on each other in a cycle, so their nodes cannot refer to each other (option D of §3).

**cquery** is where builds and queries share most. Its closure is over `ConfiguredTarget`, which a build has stored for everything it built. A cquery after a build adds only its closure nodes (§10).

### 4.8 Cycles (question 2)

**What Bazel does** (C: Bazel 9.0.0, `site/en/query/language.md`):

- Section "Cycles in the dependency graph": "The algorithms used by the query language are robust against cycles, and will not report cycles as errors." The graph `bazel query` works on "may contain cycles that do not exist in the configured target graph. Cycles in the configured target graph are detected and reported as errors by `bazel cquery` and `bazel aquery`."
- This holds for every operator. The reference gives `deps`, `rdeps`, `somepath` and `allpaths` no separate rule.
- `--order_output=full` is defined by a procedure that needs no acyclic graph: sort all nodes alphabetically; from each in turn, a post-order depth-first search that follows edges to unvisited nodes in alphabetical order; print in the reverse of the visiting order.
- `--output=minrank` and `maxrank`: "All nodes in a cycle are considered of equal rank."

So the first version's decision to fail, and its claim that Bazel fails, were wrong for `query`. They are right for cquery and aquery.

**What the design does to match.** With the tables of §4.0 nothing is needed: the search keeps a set of seen labels and ends on any graph, as today. The rest of this section applies only if closure nodes are built. The fallback it describes is then the search of §4.0.

The evaluator fails keys on a cycle and the keys that depend on them (C: `recursive_computer.go:340-380`), and errors are not stored. A node cannot refer to itself through others in any case. So:

1. `TargetClosure` and `TargetSetClosure` keys still fail if a cycle lies below them. Every closure below which there is no cycle succeeds and is stored.
2. **A function can ask to be told when a dependency failed because of a cycle**, in place of failing with it. This is one addition to the evaluation environment, opt-in per request. Only the walk uses it.
3. **The walk falls back, for the failed part only.** For a label whose closure failed, it requests `TargetDirectDependencies(label)` and goes on from the labels in it: by node where the closure succeeded, and by this rule again where it failed. It keeps the set of labels it has seen, as today, so it ends on any graph.
4. The cost is today's cost, one restart per level, for the targets on a cycle and above one. Everything else is walked by node. `BUILD` files with a cycle are faulty, so this path is rare.

Why this keeps results a function of content:

- Whether a closure fails is a property of the graph. The label set the walk yields is the same by either path. The stored value of `QueryExpansion` is that set.
- What the fallback result depends on is recorded as usual: the `TargetDirectDependencies` values it read, and the closure units it used. Removing the cycle changes one of those values, so the entry misses and the query takes the fast path again.
- `rdeps`, `allpaths` and `somepath` use the same walk. The reverse index of §4.4 is built by the walk, so it covers a universe with a cycle as well.
- `--order_output=full` uses Bazel's procedure over the walked graph. `minrank` and `maxrank` are not designed; when they are, a cycle gets one rank.
- Under fan-out, a cycle between delegated closure units is a cycle between tasks. The coordinator breaks it with `local_keys` (C: `FanOut.local_keys`), the local evaluator then finds the real cycle, and the failure comes back in `failed_keys`. The walk sees a failed dependency either way. Test T2 covers both modes.

## 5. Recommended design: fan-out

### 5.1 Units of a query

Revision 3: with tables, the units of a query are the loading and repo units only, which exist today. The closure rows below apply if closure nodes are built.

| unit | tier | delegated? |
|---|---|---|
| `QueryResult` | top | No. The action requested it, so it is evaluated locally (D3). |
| `Package`, `CompiledBzlFile` | loading | Yes, as in builds. Cold, these are 4 to 7% of builder CPU; a cold query's time is in repository rules on the worker (M1, §2.3). |
| `PackagesAtAndBelow`, `FilesInPackage` | repo | Yes, as in builds. |
| `TargetClosure`, `TargetSetClosure` | closure | Yes, by the same rule as every tier with deep entries. Each is cheap, so they matter for memory, not for CPU: a task that owns a batch holds the key states below it, and the coordinator holds stubs. |
| `QueryExpansion`, `QueryTargets`, `Target`, `TargetDirectDependencies`, `TargetReverseDependencies` | none | No. They are merges and lookups over the units above, and are evaluated by whichever task needs them. |

Nothing in the coordinator, the batches by route hash, collapsed mode or the remote batch runner changes. A query is an action with another requested key.

### 5.2 Against the fan-out decisions

- **D1, D3.** Closure units have no whole-input entries. Which entries exist depends on the key type only.
- **D5.** Both closure types are in a tier with deep entries, so they may be delegated.
- **D6, coverage.** The deep entry of a closure unit refers to its graphlet lookup result, its cut list, and the entries of the closure units directly below it (item 4: the walk stops at them, because their stop set is equal). All of these are functions of content. The node objects are kept alive through the values in the graphlets.
- **D6, height.** A closure entry is higher than its graphlet, which is higher than its node (at most about 68). Entries chain through item 4 as those of configured targets do, adding 1 to 3 per level. On bb-storage, with chains of up to 59 units, that is at most 59 × 3 = 177 where the chain decides, and about 71 where the node does: under the guard of 192 (E; gate: the uncovered counter is 0). Deeper graphs get partial coverage exactly as the `analysis` tier does (review open question 3).
- **D8.** The memo covers closure units like any unit.
- **D11.** No new data reaches the scheduler. Route hashes of closure units are used inside the coordinator only.
- **Walks under fan-out.** A walk reads nodes that other builders may have written. They are in shared storage and are reached through references in values, so no entry needs to exist on the builder that walks.

### 5.3 What is not solved

The coordinator evaluates `QueryExpansion` and `QueryTargets` itself. For a result of 10^7 targets with `--output=label_kind` it holds a `Target` key state per target. This is the review's open question 4 in another place. §5.4 gives the gate for changing it.

### 5.4 Gate for making `QueryTargets` chunks units (question 7)

**The change.** `QueryTargets.Key` joins the `closure` tier. A chunk can then be delegated, and the coordinator keeps a stub for it where it kept the chunk's `Target` key states. The price is a cut list and a deep entry per chunk and detail level.

**Workload.** A generator of synthetic key graphs exists on branch `sstriker/20261213-graph-generator` (`16e16e8`): code in `generator/`, templates in `generator/lib/*.npz`, description in `docs/graph-generator.md`. From that description (C; I read the document, not the code):

- Nine templates: the recorded graphs of bb-storage (`bbs`) and of Bonanza's own build (`bon`), and translated graphs of Bazel, ic, Selenium, Envoy and LLVM.
- It scales by strata: the project tier is instantiated s times under one root over a shared tier that is not replicated, with `--mix` as the coupling between strata. It reaches 10^7 keys, and 10^8 with `gen_stream.py`.
- It keeps each template's target graph. Re-drawing every project-tier edge fails its validation on `BUILD` edits by +127% and +170% (its §3.3), and it concludes that shape statistics alone are not evidence.
- It emits key graphs for a model of lookups (`f6go`), not a workspace of `BUILD` and `.bzl` files. It cannot drive a query on the cluster.

Step 7 therefore writes a workspace generator, with these requirements:

- **Shape from the templates.** It reads a template (`generator/lib/<name>.npz`) and emits one package per `Package` key and one target per `Target` key, with the edges between targets that the template holds. It scales the same way, by strata over a shared tier, with the coupling as a parameter. It draws no new graph from distributions.
- **A limit of the templates.** They are graphs of builds, so the edges between targets are those of one configuration: the branches of a `select()` that the build did not take are not in them. On bb-storage a query reached 237 targets and 102 packages that the build did not (M8), about 5%. The generated workspace is that much smaller than a real one of the same build, and has no `select()`. The self-check below bounds the effect.
- **Rules.** Every rule is replaced by a Starlark rule without actions that keeps the attributes holding labels. A query never analyses, so this does not change what is measured.
- **Sizes.** N targets for N = 10^5 and N = 10^6, reached by the number of strata. At least two templates, bb-storage among them, since the gates of §9 use it.
- **Check of the generator itself.** With one stratum of the `bbs` template, the result of Q1 has between 4,550 and 5,055 labels (M2: 5,055 on the real tree, of which up to 237 come from branches a build does not take), and the `deps` key restarts 20 times, within 2. Without this the scale numbers are not used.
- **Fallback.** If a template cannot be turned into a workspace: a uniform graph of N targets in N / 20 packages, 5 dependencies per target on average, 200 levels, one source file per target. Results on it are marked as such, and are not enough to decide against variant B, because a uniform graph has none of the wide packages and deep chains that drive the coordinator's memory.
- Queries: S1 `kind("rule", //...)` with `--output=label_kind`; S2 `deps(x)` with `--output=build`, where x is the top-level targets of every stratum. Both cold, repeated, and after an edit to one `BUILD` file.
- Modes: off, collapsed, and `force` with 3 builders, 2 evaluators and batches of up to 64.
- Variant A is the design as it is. Variant B has the chunks as units.

**When to do it.** Measure A first. Build B only if, at N = 10^6 under `force`, either holds:

- the coordinator's peak heap above its heap at the start of the action is more than 2 GiB (which projects to more than 20 GiB at 10^7); or
- the coordinator holds more than 25% of all key states the query creates across builders.

If neither holds, the question is closed until a larger tree shows otherwise.

**Thresholds for B against A**, same machine and session, three runs:

| metric | threshold |
|---|---|
| Coordinator peak heap, `force`, N = 10^6 | at most 0.25 × A, and at most 1 GiB |
| Key states held by the coordinator at its peak | at most 10% of the query's |
| Resolves and tag writes, cold, each mode | at most A + 4 × chunks + 1% |
| Resolves, repeated query | 1, as A |
| Resolves and tag writes after the edit | at most A + 4 × changed chunks + 50 |
| Wall and CPU of each process, off and collapsed | at most A × 1.05 + 1 |
| Wall, `force` | at most A |
| Duplication factor, `force` | at most 1.05 |
| Deep entries | uncovered counter 0; largest height at most 192 |
| Stored tags between off, collapsed and `force` | identical (the review's P1 and P2) |
| bb-storage: the build gate, and Q3 and Q5 | builds: equal counts. Q3, Q5: wall and CPU at most × 1.05 + 1; tag writes at most + 4 × chunks |

A failed threshold means the chunks stay ordinary keys.

## 6. Recommended design: streaming

Revision 3: the measurements put this lower in the plan (§2.4). Cold, nothing can be printed before the repositories exist; warm, a query takes seconds. The design is unchanged.

The user decided: streaming is required only for unordered output (`--order_output=no`), and line order may then depend on scheduling. Ordered output need not stream. This section is rewritten for that. §6.6 lists what was dropped.

### 6.1 What is streamed

| part of the work | `--order_output=no` | ordered (default, `deps`, `full`) |
|---|---|---|
| Definitions (`label_kind`, `build`, later proto): one `QueryTargets` key per chunk of labels | Each finished chunk is printed | Not streamed. The client prints after completion, as today. |
| Expansion of per-package expressions (`//...`, `kind(x, //...)`) | Optional (§6.5) | Not streamed |
| Expansion of `deps`, `rdeps`, paths | Not designed (§6.5) | Not streamed |

### 6.2 Why the builder must push

- A key's function runs again only when all its missing dependencies are done (C). `QueryResult` cannot look at half-finished work.
- Execution events may be dropped by the scheduler, and only the last one is kept (C: `ExecuteResponse.Executing.last_event`). An event therefore only announces parts early. A part whose event is lost is printed at the end, from the final value.
- Letting the client pull pieces with one action each is stateless, but every action is a new evaluation that validates the expansion again. That is quadratic in the number of pieces (E), unless the builder keeps state.

### 6.3 Mechanism: finished parts in events

1. **Part types.** A key type is marked in the schema as a *result part* (an option on its key message, next to `key_description`). `QueryTargets.Key` is marked. The mark is global and has no effect on what is stored.
2. **Finished parts, inline.** When the action asks for it, the evaluator checks on its progress tick which direct dependencies of each requested key have a part type and are evaluated and uploaded. It puts the key references and graphlet references of those it has not announced yet into the event itself, as `Progress.finished_parts`, in the shape of `EvaluatedKey`. The list is bounded (256 parts per event); the rest waits for the next tick. No object is written for this: the parts are values that are stored anyway (user's decision on question 10).
3. **Opt-in.** `Action.stream_partial_outcomes`, a boolean. Like `fan_out`, it is scheduling data: not in `ActionTagKeyData`, not in any tag key. The client sets it only with `--order_output=no`. Builds and ordered queries pay nothing.
4. **Client.** On each event it prints the parts listed in it that it has not printed, remembering the references of their top-level nodes. On completion it reads the final value as today and skips the subtrees with those references. It finds them because `buildQueryTargets` inserts the top-level nodes of the parts into the result as they are (C).
5. **Caching.** The value of `QueryResult` and its entries are exactly as today. When the whole-build entry hits there are no events, and the client prints the final value.
6. **Loss.** A dropped event loses only an early announcement. Its parts are announced in no later event, and the client prints them from the final value. Nothing depends on an event.
7. **Fan-out.** Parts are evaluated by the coordinator (§5.1), which sees them finish. If chunks become units (§5.4), a delegated part finishes in the coordinator when it is resumed, so the same check works.

### 6.4 Bazel's flags

Bazel's reference (C: `language.md`, "On the ordering of results"): the default `auto` "prints results in lexicographical order", except that with `somepath` they are printed in `deps` order; with `no`, "the outputs will be printed in arbitrary order. This is generally the fastest option".

| flag | meaning here |
|---|---|
| `--order_output=auto` (default) | Label order, as today. Not streamed. `somepath` prints in path order once step 6 exists; until then in label order. |
| `--order_output=no` | Parts are printed as they finish, then the rest. The same set of lines as the ordered output. |
| `--order_output=deps`, `full` | Bazel's `full` procedure (§4.8). `deps` uses the same order, which is one of the topological orders Bazel allows. It needs a list type that is ordered but not sorted, and a field in the `QueryResult` key. Not streamed. Step 6. |
| `--output=label`, `package` | No definitions are needed, so step 5 streams nothing for them. §6.5 is their option. |
| `--output=label_kind`, `build` | Definitions stream by parts with `--order_output=no`. |
| `--output=streamed_proto`, `proto`, `jsonproto`, `xml` | Full definitions, rendered by the client. They stream by parts like `build`; both proto forms can be written piece by piece. Step 6. |
| `--output=graph`, `minrank`, `maxrank` | Bazel does not support `--order_output=no` for these. Not designed. |

### 6.5 Streaming the expansion (optional, not in the plan)

- **Per-package expressions.** The per-subpackage `QueryExpansion` keys can be marked as parts, and an event can then list finished parts below an unfinished one. Their label sets are disjoint by package. The final label tree is merged and split again, so the client cannot skip by reference; it skips the labels whose package lies under a subpackage it printed. Not in the plan of revision 3: cold, the wait is for repositories, before any package can finish. It is reconsidered if a workload shows packages finishing over a long time.
- **`deps` and other walks.** Not designed. Finished closure units below the roots could be published, but their label sets overlap, so the client would have to remove duplicates by label. With tables or stored closures, the search is short on a warm tree (E; gate of step 1). When they are not, the wait is package loading.

### 6.6 What the user's decision removed

| removed | why it existed |
|---|---|
| The ordered list of parts declared by the function (`ReportParts`), kept between runs | To know which parts form a prefix. A mark on the key type replaces it. |
| Prefix computation in the evaluator, and part indexes in snapshots | Output in label order had to be printed in final order. |
| The gate "output byte-identical with streaming on and off" | Only ordered output has one right byte sequence. The gate is now "the same set of lines". |
| Streaming of the definitions for `--order_output=deps` and `full` | Ordered. |
| A prefix of an unfinished part in a snapshot | Needed only for ordered streaming of the expansion. |

What stays: finished parts in events, the opt-in field of the action, and skipping printed subtrees by reference. Snapshot objects without tags were replaced by lists inline in events (question 10).

## 7. Storage exposure

Payloads are encrypted. What storage can read is the header of each object (its references, their heights and degrees), the tag keys (hashes), and the timing and volume of operations.

| new item | what it reveals | assessment |
|---|---|---|
| Tags of closure units: initial entry, graphlet, cut list, deep entry | The number of targets with dependencies in queried closures, and when queries run. Keys are hashed. | The same kind as the `analysis` tier, for more targets: queries reach targets that were never built. |
| Deep entries of closure units (D6 item 4) | Which closure entries lie directly below which: the shape of the target graph, without labels. | The exposure D6 accepts for configured targets, extended to the queried part of the target graph. A storage operator could match the shape against public repositories. |
| Node objects | The same adjacency, and each node's height up to the guard. | Nothing beyond the row above when the tier exists. With C1 alone (steps 1 and 2) the nodes are the only place it shows. |
| `TargetSetClosure` | How many chunks an operand set has: its size, roughly. | As the label B-trees of `QueryExpansion` today. |
| `TargetReverseDependencies` | The number and size of its objects: about the number of edges. One tag per universe and flag. | Low. |
| Finished parts in events | Nothing in storage: no object is written. Events are encrypted to the client. The scheduler sees their size and timing. | As progress events today. |
| Scheduler | Nothing new (D11). | |

The decision that mattered was whether the shape of the target graph may be visible for everything that is queried, not only for what is built. The user accepted it (question 4). The alternative that hides it is option B, at the cost given in §3, or closure keys that hold labels only and no references, which brings back one key lookup per target.

## 8. Decisions

| # | decision |
|---|---|
| QD1 | **Closure nodes (option C).** One `TargetClosure` key per target with dependencies. Its value refers to a node object that refers to the nodes of its dependencies. Walks read objects, not keys. |
| QD2 | **`TargetSetClosure`** per chunk of a label B-tree gives one root for any operand set. |
| QD3 | **A height guard of 64 on node references**, by object height only. An edge beyond it is `cut` and is followed through the key. |
| QD4 | **A `closure` tier** in the frontier with the stop set of the `analysis` tier, after the fan-out review's plan has landed. Built as ordinary keys first (C1), so that steps 1 and 2 do not depend on it. |
| QD5 | **`rdeps` by one walk first, then a reverse index** keyed by the reference of the universe's root node. No summaries in nodes for now. |
| QD6 | **`allpaths` and `somepath`** on the walk and the index. `somepath` yields the shortest path, ties broken by label. |
| QD7 | **`loadfiles` and `buildfiles`** on materialised load closures per `.bzl` file. **`same_pkg_direct_rdeps`** per package. |
| QD8 | **No change to what fan-out is.** Query units are the loading units and the closure units. Query keys that merge are not units. |
| QD9 | **Streaming by lists of finished parts, inline in execution events** and bounded in size, asked for by a field of the action that never reaches a tag key. Parts are the dependencies of the requested key whose type is marked as a result part. No object is written for it, and a dropped event only delays output. The cached value does not change. |
| QD10 | **Only `--order_output=no` streams** (user's decision). Label order remains the default and is printed after completion, as today. |
| QD11 | **The expansion is not streamed.** The design for per-package expressions with `--order_output=no` (§6.5) is kept but is not in the plan. Walks are not streamed. |
| QD12 | **Queries tolerate cycles between targets, as Bazel's do.** The search over tables does so as it is. If closure nodes are built, keys below which a cycle lies fail, and the walk is told so and continues by the search for that part (§4.8). cquery and aquery report cycles as errors, as Bazel's do. |
| QD13 | **Every step has a gate with thresholds as numbers, from M1 to M9**, and the build gate of the fan-out review §6 must hold with equal counts after every step. |
| QD14 | **cquery and aquery reuse the three mechanisms** (§10) and are not designed here. |
| QD15 | *Replaced by QD21.* (Closure keys read `Target`, the key builds read.) |
| QD16 | **`QueryTargets` chunks become units only if the gate of §5.4 says so.** |
| QD17 | **The shape of the queried target graph may be visible to storage** (user's decision on question 4). |
| QD18 | **The `closure` tier lands together with the fan-out follow-up's frontier change**, so that every tag key changes once (user's decision on question 1). |
| QD19 | **A new query on an unchanged tree relies on the builder's memo first** (D8-style soft state). A stored whole-input entry for `TargetSetClosure` is added only if step 8's gate for that case fails with the memo (user's decision on question 3). |
| QD21 | **Queries have no keys per target** (revision 3). Dependencies come from one `PackageDependencies` table per package, with explicit and implicit edges in one value; filters and definitions read the `Package` value. This replaces QD15 and comes before QD1. |
| QD22 | **Closure nodes, `TargetSetClosure`, the height guard, the `closure` tier and the reverse index (QD1 to QD5) are built only if the scale gate of step 7 asks for them.** QD18, QD19 and QD20 apply to them when they are. |
| QD23 | **Cold gates are "no worse".** Cold time is external repositories, which this design does not touch. |
| QD24 | **`--keep_going` for query is designed in `docs/query-keep-going.md`** (user's decision on question 12). |
| QD25 | **Splitting `deps` by label range is not decided now.** It is revisited with the numbers of the scale step (user's decision on question 6). |
| QD20 | **The height guard of 64 is provisional.** It is fixed only after node and entry heights are measured on a repository deeper than bb-storage. Until then no closure entry is written to a store that is meant to last (user's decision on question 8; the restriction on stores was confirmed by the user). |

## 9. Plan and gates

Rewritten in revision 3. Bazel 9.3.3 only, with the distdir of `claude/refgraph-tools`. `bazel test //...` and `reformat` after every step. One commit per step.

**Common to every gate.**

- Machine, cluster, tree and scripts of `docs/query-measurements.md` (`tools/query-measurements/`), candidate and control in the same session. Three runs; the median for times; counts in every run. Cold runs repeat within 10%, so cold thresholds are control × 1.10.
- *Build gate:* `//cmd/bb_storage` cold, after the edit, and no-op, against the tree before the step. Wall and CPU of each process at most control × 1.05 + 1 (cold: × 1.10). Keys, resolves and tag writes within 0.5% of the control, and the no-op at 1 resolve. Reference values: M9.
- *Correctness:* for Q1 to Q4, QU and one query per operator in the unit tests, the output is identical to the output before the step.
- A failed threshold blocks the step. It is not a reason to change the threshold.

| step | what | gate |
|---|---|---|
| 0 | **Baseline.** Done for M1 to M9, except peak heap, N' and E of Q1, and `--output=build` and `label_kind` timings. Add those, and a counter of keys created per type per query. | The missing cells of §2.3 filled. |
| 1 | **`PackageDependencies`; the search reads tables; `rdeps` without its second pass; filters and `QueryTargets` read `Package`.** The old path stays behind `BONANZA_PROTO_QUERY_TABLES=0`. | Q1 as a new query on a warm tree (M4: 15,597 keys, 31,200 resolves, 4.53 s): at most 7,000 keys, 14,000 resolves, 2.5 s. Q1 after the edit (M5: 15,841; 31,975; 4.99 s): at most 7,200 keys, 14,500 resolves, 2.8 s, 210 tag writes. QU as a new query (22,544 keys; 6.52 s): at most 8,300 keys and 3.5 s. Q3 as a new query (15,566 keys): at most 7,000. Q2 as a new query (5.57 s): at most 3.5 s. Q4 as a new query (1,060 keys): at most 1,060. No `Target` and no `TargetDirectDependencies` key is created by any query. Q1 after a build (M8: 11,752 calls, 11,922 tag writes, 8.6 s): at most 2,000 calls, 4,500 tag writes, 5 s. Q1 with implicit dependencies after QU without: `PackageDependencies` computed only for packages not reached before. Q1 cold (M1): wall at most 144 s, builder CPU at most 45.5 s, tag writes at most 41,904. Repeat: 1 resolve. Queries on test graphs with a cycle give today's output. |
| 2 | **`allpaths`, `somepath`, `same_pkg_direct_rdeps`** on the search over tables. `somepath` yields the shortest path, ties broken by label. | `allpaths(a, b)` equals `rdeps(deps(a), b)` on the test graphs and on bb-storage for two pairs. `somepath` is equal over 10 runs. As new queries on a warm tree, each reaches at most the keys of `deps` of its first argument + 50. |
| 3 | **`loadfiles`, `buildfiles`.** | Results equal to Bazel 9.3.3 on bb-storage for three targets each (labels made canonical). No new unit types. |
| 4 | **Reverse index** (§4.4), keyed by the universe expression while there are no nodes. Only if, after step 1, `QueryExpansion` takes more than 20% of builder CPU in Q2 as a new query. | Q2 as a new query: `QueryExpansion` function time at most a quarter of step 1's; keys and resolves at most step 1's + 10. |
| 5 | **Streaming of definitions for `--order_output=no`** (§6.3). Only if step 0 shows that, for `--output=build` or `label_kind` on QU, more than 30% of warm wall time passes after the expansion is done. | With `--order_output=no`: time to the first line at most (time until the expansion is done) + 2 s. The sorted output equals the ordered output, and no line is printed twice. Without the flag, output and every count equal those before the step. Stored tag keys and the references they point to identical with streaming on and off. `ActionTagKeyData` unchanged by the new field. Builder CPU with streaming on at most off × 1.01 + 1. With every event dropped, the output is still complete. No object and no tag is written that is not written with streaming off. |
| 6 | **`--order_output=deps`/`full`; proto outputs.** | Order equal over 10 runs, and equal to Bazel 9.3.3's `--order_output=full` on bb-storage for Q1 and on a test graph with a cycle. `streamed_proto` parses with Bazel's `build.proto`. |
| 7 | **Scale.** The workspace generator of §5.4; `deps` and `rdeps` over the top-level targets at N = 10^5 and 10^6, with step 1's code. | The templates are those of `generator/lib/` on `sstriker/20261213-graph-generator` (`16e16e8`); `bbs` and at least one other. Recorded: `QueryExpansion` function time and its share of builder CPU, restarts, peak heap of the builder, keys reached, wall; cold, as a new query, and after an edit. **Closure nodes (QD1 to QD3, as ordinary keys) are built if**, at N = 10^6 as a new query on a warm tree, the `deps` key takes more than 30% of builder CPU or more than 60 s in its function, or the builder's heap for the query exceeds 4 GiB. **The tier (QD4) is added if**, with nodes, closure keys are more than 30% of the keys a new query reaches, or the coordinator's memory fails §5.4's condition. |
| 8 | **Closure nodes, then the tier** (only by step 7). Steps 1 to 3 of revision 2: `TargetClosure` on the tables, the walk with its fallback, `TargetSetClosure`; then the tier with the fan-out follow-up's frontier change (QD18). | At N = 10^6: the conditions of step 7 no longer hold. On bb-storage: keys reached by Q1 as a new query at most step 1's + N' + 50 without the tier, and at most step 1's − 900 with it; after the edit of M5, resolves at most step 1's + 4 × N' and tag writes at most + 2 × N'. Tests T1 (a chain of 300), T2 (cycles, single builder and `force`), T5 and the review's P1, P2, P8, P13. Uncovered counter 0, largest deep entry height at most 192. The guard is fixed from a deeper repository first (QD20). |
| 9 | **Fan-out run** at N = 10^6 under `force` (3 builders, 2 evaluators, batches of up to 64). | Completes. 0 mismatches against a single builder on the keys two single runs agree on. Duplication at most 1.05. Stored tags identical between off, collapsed and `force`. §5.4 decides on `QueryTargets` chunks. |

Not in the plan, and reported to the coordinating session because they bound what this plan can reach:

- **The lower tiers** are about 5,500 of the 6,500 keys Q1 reaches after step 1. Fewer lookups there come from the fan-out work (F1, F3, D8), not from this design.
- **Signature verification** is 35% of builder CPU in warm runs, a cost per tag resolution.
- **Failures.** A query fails if one package fails to load, and failing queries are evaluated again every time. `docs/query-keep-going.md` designs `--keep_going` for this.

## 10. cquery and aquery (notes only)

- **cquery** asks about configured targets. `ConfiguredTarget` is already a unit of the `analysis` tier, and a cquery after a build finds them stored. The same three mechanisms apply: a closure node per configured target (key: label and configuration), built from the dependencies a `ConfiguredTarget` resolved; a tier above `analysis`; and results as parts. The cost is different in kind: a cold cquery analyses targets, which a cold query does not. A cycle between configured targets is an error, as in Bazel (§4.8), so its closure keys need no fallback.
- **aquery** lists the actions of configured targets. Its result is a concatenation per configured target, which is what parts stream. It adds no closure of its own.
- Both need a `ConfiguredTarget` to expose its direct configured dependencies. Whether its value does was not checked.

## 11. Questions and answers

All questions of revisions 1 to 3 are answered by the user. Numbers are those of the first version.

| # | question | answer | recorded as |
|---|---|---|---|
| 1 | Land the `closure` tier with the fan-out follow-up's frontier change? | Yes, if the tier is built. | QD18 |
| 2 | Cycles between targets | Tolerated, as in Bazel. The addition to the evaluation environment (a function is told that a dependency failed because of a cycle) comes only if closure nodes are built. | QD12 |
| 3 | A new query on an unchanged tree | The builder's memo first. A stored entry for `TargetSetClosure` only if the gate fails with it. | QD19 |
| 4 | The shape of the queried target graph visible to storage | Acceptable. | QD17 |
| 5 | Tags for builds and queries | Confirmed: builds and queries share tags. A query writes 2 tags per package and none per target. | QD21, §4.7 |
| 6 | Splitting very large `deps` results by label range | Not now. Revisit with the numbers of the scale step. | QD25 |
| 7 | `QueryTargets` chunks as units | The condition of §5.4 is accepted: at 10^6 targets under `force`, the coordinator's heap grows by more than 2 GiB, or it holds more than 25% of the key states. | QD16 |
| 8 | The guard of 64 | Measure a deeper repository first. No closure entry goes into a store that is meant to last until the guard is fixed. | QD20 |
| 9 | `--order_output=no` and scheduling | Line order may depend on scheduling. Ordered output need not stream. | QD10 |
| 10 | Snapshots as objects without tags | No. Finished parts are sent inline in events, bounded in size. No object is written that nothing refers to. A dropped event loses only a progress update. | QD9, §6.3 |
| 11 | The scale generator | Pushed to `sstriker/20261213-graph-generator` (`16e16e8`). Step 7 uses its templates. | §5.4, §9 step 7 |
| 12 | `--keep_going` and failures | Design it next. | QD24, `docs/query-keep-going.md` |
| 13 | Tables per package first; closure nodes, the tier and the reverse index only by the scale gate | Accepted. | QD21, QD22 |

Open questions that remain are those of `docs/query-keep-going.md`.

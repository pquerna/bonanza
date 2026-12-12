# Query design: efficient, fanned out, streamed (2026-12-12)

Design document. Docs only: nothing in this branch changes code. Base: `sstriker/20261211-proto-fanout` (`6c614db`). It builds on `docs/fanout-design-review.md` (branch `sstriker/20261212-fanout-design-review`) and uses its decisions D1 to D12 by number.

What was read: `pkg/model/analysis/query_result.go`, `query_expansion.go`, `query_targets.go`, `target_direct_dependencies.go`, `frontier.go`; `pkg/model/evaluation/fanout.go`, `environment.go` and the unblocking code of `recursive_computer.go`; `evaluation.pr`, `analysis.pr`, `remoteexecution.proto`; `pkg/bazelclient/commands/query/do_query.go` and `commands/build/evaluation.go`; `docs/proto-fanout.md`; the fan-out review; and the query language reference in Bazel's source at tag 9.0.0 (`site/en/query/language.md`; `bazel.build` itself is not reachable from this session).

Nothing was built or run. Each claim is marked **C** (confirmed by reading the code or a number in the documents above) or **E** (my estimate or argument). Every E that the plan depends on has a gate in §9.

**Revision 2** takes in the user's answers to open questions 4, 5, 7 and 9, and a check of question 2 against Bazel's documentation. What changed: closure keys read `Target` and no longer `TargetDirectDependencies` (§4.1); a section on what builds and queries share, with tag counts (§4.7); cycles are tolerated, as in Bazel (§4.8); a gate for making `QueryTargets` chunks units (§5.4); and a smaller streaming design, for unordered output only (§6).

**Numbers.** A parallel session is measuring today's query cost on bb-storage. Its numbers were not available when this was written. §2.3 lists the measurements the gates need (M1 to M9) with empty cells. The thresholds of §9 are written against those cells, so they need no change when the numbers arrive.

## 1. The four questions, in short

| question | answer |
|---|---|
| Does Bonanza support query? | **Yes, partly.** `bazel query` works, with `--output=label`, `label_kind`, `build` and `package`, and `--[no]implicit_deps`. Target patterns, set operations, `deps`, `rdeps`, `kind`, `filter`, `attr`, `labels`, `tests`, `some`, `siblings`, `visible` and a few internal operators (`tag`, `rules`, `executables`, `packages`) are evaluated. `somepath`, `allpaths`, `same_pkg_direct_rdeps`, `buildfiles` and `loadfiles` parse but return "not supported yet". There is no `--order_output`, no proto, XML or graph output, and no `cquery` or `aquery` (C). |
| Is it efficient? | **For patterns and per-target filters, yes. For `deps` and `rdeps`, no.** `//...`, set operations and filters are evaluated per package, merged as B-trees and never held in memory in full. `deps` is one breadth-first search inside one key that restarts once per level. `rdeps` does that twice and inverts the graph in memory. A different query on the same tree looks every target up again (§2). |
| Can it use fan-out the same way? | **Yes, with one new tier.** The expensive part of a cold query is loading packages, and `Package` and `CompiledBzlFile` are already units. The design adds per-target closure keys as units of a new `closure` tier, under the rules of D1, D5 and D6. Nothing else about fan-out changes (§5). |
| Can it stream results? | **Not today; yes with a small protocol addition.** The client waits for the whole `QueryResult` and then reads the result B-tree from storage. With `--order_output=no`, the builder publishes snapshots of the finished pieces of the result in its execution events, and the client prints them as they arrive. Ordered output is not streamed (the user's decision). The cached value is unchanged (§6). |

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

### 2.3 Measurements needed (to be filled from the parallel session)

Workload and machine as the fan-out review §6: bb-storage on a fresh demo cluster. Queries:

- Q1 `deps(//cmd/bb_storage)`
- Q2 `rdeps(//..., //pkg/util)` (or the universe the measuring session used, if `//...` does not load)
- Q3 `kind(go_library, //...)` with `--output=label_kind`
- Q4 `deps(//cmd/bb_storage, 2)`
- Q5 `deps(//cmd/bb_storage)` with `--output=build`

| # | measurement | value |
|---|---|---|
| M1 | Q1 cold (empty storage): wall, CPU-s of builder / frontend / shards, resolves, tag writes, key states, peak heap | |
| M2 | Q1: N (labels in the result), N' (targets with at least one dependency), E (edges), D (levels), restarts of the `deps` key, labels decoded over all runs | |
| M3 | Q1 again, same tree: resolves, wall | |
| M4 | Q4 after Q1, same tree (a new query on a warm tree): resolves, tag writes, wall, split into the lower tiers (source, repo, loading) and the rest | |
| M5 | Q1 after an edit that adds one dependency to a mid-level `BUILD` file: resolves, tag writes, keys computed, wall | |
| M6 | Q2 cold and after Q1: as M1; plus the peak heap | |
| M7 | Q3 and Q5 cold and warm: as M1; plus the time from the start to the first line of output, and the share of wall time spent after `QueryExpansion` is done | |
| M8 | Q1 after a build of `//cmd/bb_storage`, and that build after Q1: as M1 (what queries and builds share) | |
| M9 | The build benchmark of the fan-out review §6 on the same tree and day: the control for "no regression for builds" | |

## 3. Options for `deps` and `rdeps`

| option | what | cold cost | new query, same tree | edit | verdict |
|---|---|---|---|---|---|
| **A. Keep the search, fix the restarts** | Per level, request everything known; or one key per level | D restarts stay unless the search moves into keys. No reuse between closures. | 2 resolves per target | per target | Rejected: it treats item 1 of §2.2 only. |
| **B. Materialised closures** | `TargetClosure(label)` yields the sorted B-tree of every label in its closure. `deps(S)` is a merge of B-trees. | The sum of all closure sizes. The fan-out review rejected the same shape for lease lists: closures average 14,057 keys for configured targets, so tens of millions of labels for 25,000 targets, and merging overlapping sets touches most nodes (C: review §2.2). | Best: O(result) reads, sorted, no memory. | Every ancestor's closure is merged again. | Rejected as the general mechanism. Kept for small graphs (the load graph of `.bzl` files, §4.6). No depth limit, no paths. |
| **C. Closure nodes (a Merkle DAG)** | `TargetClosure(label)` yields a reference to a node object: the target's direct dependencies, each with a reference to the dependency's node. A walk reads objects, not keys. | O(N + E), each target once, in parallel. | One object read per target with dependencies; no tags. | One cheap key per ancestor. | **Chosen**, with a height guard (§4.2). |
| **D. Edge tables per package** | `PackageEdges(package)` yields every target's direct dependencies. | O(packages) keys. | Key lookups per package and level: restarts return. | One key per edited package. | Rejected: packages may depend on each other in a cycle, so tables cannot refer to each other, and the walk needs keys again. |

Two ways to key C:

| | C1: ordinary keys | C2: units of a new tier (chosen) |
|---|---|---|
| Lookup of a closure that exists | Through the initial entry and the dependency values: every closure key below is validated, 2 resolves each | Through the tier's deep entry: its cut keys (the packages below) and 2 resolves |
| New query on a warm tree | about 2 × N' resolves | the lower tiers, as any edit build, plus 2 resolves per operand chunk (§4.3) |
| Stored | initial entry and graphlet per key | the same, plus a cut list and a deep entry per unit |
| Fan-out | evaluated by whoever needs it | delegatable like any unit with deep entries |

The plan builds C1 first (steps 1 and 2), because it changes no frontier, and turns it into C2 in step 3. If the gate of step 3 fails, C1 stays.

## 4. Recommended design: efficiency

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
- **Same tree, same builder.** D8's memo is keyed by the build identity, which two queries on one tree share. With it, a second query on a builder that has seen the tree needs no resolve for the lower tiers (E; gate in step 3). This is soft state, and it is what the design relies on (QD19). If the gate fails with the memo, `TargetSetClosure` gets a whole-input entry: one tag per root chunk per state of the inputs.
- **Cost of the tier.** Per target with dependencies: a cut list and a deep entry, in addition to the initial entry and the graphlet. That is about 2 more tag writes per unit, and a cut list as long as the packages in its closure. The `analysis` tier pays the same per configured target today. Step 3's gate bounds it.
- **The frontier hash changes**, because it is part of `ActionTagKeyData` (C: comment in `frontier.go`). Every tag key changes once, so the first build after the rollout is cold. The fan-out follow-up changes the frontier as well (D4). Both land together (QD18).
- **Builds are not affected otherwise.** `BuildResult` expands its target expression through `QueryExpansion` (C: `build_result.go`, `allQueryLabels`), so a build depends on closure keys only if its expression uses `deps()` or another graph operator. The build gate requires equal counts (§9).

### 4.4 `rdeps`

- **Step 2: by walk.** `rdeps(u, x)` walks the closure of u once and computes, bottom-up with a memo, which nodes reach x. With a depth limit it builds the reverse map of the walked part, as today. This removes the second pass and all restarts. It still reads every node of the universe.
- **Step 4: a reverse index.** `TargetReverseDependencies{closure node reference, include_implicit_deps}` yields a B-tree from label to the labels that depend on it directly, for the whole closure below that node. It is keyed by the reference of the universe's root node, which is content: two expressions with the same universe share it, and so do all users of that tree. It is built by one walk and a sort. `rdeps(u, x, n)` then reads only the entries it visits: O(result × log N) object reads.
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
| `Target(t)` | reads, writes (`ConfiguredTarget`, `VisibleTarget`, transitions, toolchains) | reads, writes (`kind`, `attr`, `label_kind` and `build` output, and the closure) | 2 per target, shared |
| `QueryExpansion` of target patterns, `PackageTargets` | reads, writes (`BuildResult` expands its targets with it) | reads, writes | shared |
| `VisibleTarget`, `ConfiguredTarget`, `TargetProvider`, `ResolvedToolchains`, the execution tier | reads, writes | never | build only |
| `TargetDirectDependencies(t)` | never | today: every `deps` and `rdeps`. Design: only below a cycle (§4.8) | 2 per target, query only |
| `TargetClosure(t)`, `TargetSetClosure`, node objects, `TargetReverseDependencies` | never | reads, writes | 4 per target with dependencies with the tier, 2 without it; query only |
| `QueryResult`, `QueryTargets` | never | reads, writes | query only |

The tag counts are estimates: an ordinary key stores an initial entry and a graphlet, and a unit adds a cut list and a deep entry. They follow from the 2.3 tag writes per key of the measured cold build. M1 and M8 replace them.

**Tags written per target with dependencies**, counting only the keys that exist once per target before configuration. A build also writes its configured keys in every row, and they are the same in all of them.

| | today | first version of this design | this revision, tier (C2) | this revision, no tier (C1) |
|---|---|---|---|---|
| build only | 2 (`Target`) | 2 | 2 | 2 |
| query only (`deps`) | 4 (`Target`, `TargetDirectDependencies`) | 8 | 6 (`Target`, closure) | 4 |
| build, then query | the query adds 2 | adds 6 | adds 4 | adds 2 |
| query, then build | the build adds 0 | adds 0 | adds 0 | adds 0 |

- A source file has 2 (`Target`) in every row and column. It gets no closure key.
- The first version read `TargetDirectDependencies`, which no build reads, so a query after a build wrote 6 tags per target and shared none. Reading `Target` removes 2 of them and makes the definition a build loaded the direct input of the closure. This is the change made to maximise sharing.
- "About 4 against about 2" in the first report compared the query-only keys alone: closure against `TargetDirectDependencies`. With this revision that comparison is 4 against 2 with the tier, and 2 against 2 without it.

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

**What the design does to match.** The evaluator fails keys on a cycle and the keys that depend on them (C: `recursive_computer.go:340-380`), and errors are not stored. A node cannot refer to itself through others in any case. So:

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

| unit | tier | delegated? |
|---|---|---|
| `QueryResult` | top | No. The action requested it, so it is evaluated locally (D3). |
| `Package`, `CompiledBzlFile` | loading | Yes, as in builds. This is where a cold query spends its time (E; M1 and M7 show the share). |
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

**Workload.** The coordinating session reports a generator of synthetic key graphs that is not pushed, so I have not read it. As reported: it is calibrated on nine projects (bb-storage and Bonanza's own build recorded; Bazel, ic, Selenium, Envoy and LLVM translated), keeps each template's real target graph, and scales by replicating a template's project tier in strata over a shared infrastructure tier, with optional coupling between strata. It emits key graphs for a simulator, not `BUILD` and `.bzl` files, so it cannot drive a query on the cluster. Step 10 therefore writes a workspace generator, with these requirements:

- **Shape from the templates.** It takes the target graph from that generator's templates: the out-degree of each target, the depth, the package sizes, and the `select()` branches where a template has them. It scales the same way, by strata over a shared tier, with the coupling as a parameter. It does not draw a new graph from distributions: the coordinating session reports that redrawing the target graph by type, degree and height missed its validation on `BUILD` edits by +127% to +170%.
- **Rules.** Every rule is replaced by a Starlark rule without actions that keeps the attributes holding labels. A query never analyses, so this does not change what is measured.
- **Sizes.** N targets for N = 10^5 and N = 10^6, reached by the number of strata. At least two templates, bb-storage among them, since the gates of §9 use it.
- **Check of the generator itself.** With one stratum of the bb-storage template, Q1's N, N', E and D are within 10% of M2 on the real tree. Without this the scale numbers are not used.
- **Fallback.** If the templates are not available: a uniform graph of N targets in N / 20 packages, 5 dependencies per target on average, 200 levels, one source file per target. Results on it are marked as such, and are not enough to decide against variant B, because a uniform graph has none of the wide packages and deep chains that drive the coordinator's memory.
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

The user decided: streaming is required only for unordered output (`--order_output=no`), and line order may then depend on scheduling. Ordered output need not stream. This section is rewritten for that. §6.6 lists what was dropped.

### 6.1 What is streamed

| part of the work | `--order_output=no` | ordered (default, `deps`, `full`) |
|---|---|---|
| Definitions (`label_kind`, `build`, later proto): one `QueryTargets` key per chunk of labels | Each finished chunk is printed | Not streamed. The client prints after completion, as today. |
| Expansion of per-package expressions (`//...`, `kind(x, //...)`) | Optional (§6.5) | Not streamed |
| Expansion of `deps`, `rdeps`, paths | Not designed (§6.5) | Not streamed |

### 6.2 Why the builder must push

- A key's function runs again only when all its missing dependencies are done (C). `QueryResult` cannot look at half-finished work.
- Execution events may be dropped by the scheduler, and only the last one is kept (C: `ExecuteResponse.Executing.last_event`). A stream of deltas would lose data. A snapshot that replaces the previous one does not.
- Letting the client pull pieces with one action each is stateless, but every action is a new evaluation that validates the expansion again. That is quadratic in the number of pieces (E), unless the builder keeps state.

### 6.3 Mechanism: snapshots of finished parts

1. **Part types.** A key type is marked in the schema as a *result part* (an option on its key message, next to `key_description`). `QueryTargets.Key` is marked. The mark is global and has no effect on what is stored.
2. **Snapshots.** When the action asks for it, the evaluator checks on its progress tick which direct dependencies of each requested key have a part type and are evaluated and uploaded. If there are more than last time, it writes one object: the list of their key references and graphlet references, in the shape of `EvaluatedKey`. The reference of that object goes into the event, as `Progress.partial_outcomes`, with the number of parts done.
3. **Opt-in.** `Action.stream_partial_outcomes`, a boolean. Like `fan_out`, it is scheduling data: not in `ActionTagKeyData`, not in any tag key. The client sets it only with `--order_output=no`. Builds and ordered queries pay nothing.
4. **Client.** On each event it reads the snapshot and prints the parts it has not printed, remembering the references of their top-level nodes. On completion it reads the final value as today and skips the subtrees with those references. It finds them because `buildQueryTargets` inserts the top-level nodes of the parts into the result as they are (C).
5. **Caching.** The value of `QueryResult` and its entries are exactly as today. When the whole-build entry hits there are no events, and the client prints the final value.
6. **Loss and expiry.** A snapshot object has no tag. If the client cannot read it, it waits for the next one or for the end. Nothing depends on a snapshot.
7. **Fan-out.** Parts are evaluated by the coordinator (§5.1), which sees them finish. If chunks become units (§5.4), a delegated part finishes in the coordinator when it is resumed, so the same check works.

### 6.4 Bazel's flags

Bazel's reference (C: `language.md`, "On the ordering of results"): the default `auto` "prints results in lexicographical order", except that with `somepath` they are printed in `deps` order; with `no`, "the outputs will be printed in arbitrary order. This is generally the fastest option".

| flag | meaning here |
|---|---|
| `--order_output=auto` (default) | Label order, as today. Not streamed. `somepath` prints in path order once step 8 exists; until then in label order. |
| `--order_output=no` | Parts are printed as they finish, then the rest. The same set of lines as the ordered output. |
| `--order_output=deps`, `full` | Bazel's `full` procedure (§4.8). `deps` uses the same order, which is one of the topological orders Bazel allows. It needs a list type that is ordered but not sorted, and a field in the `QueryResult` key. Not streamed. Step 8. |
| `--output=label`, `package` | No definitions are needed, so step 6 streams nothing for them. §6.5 is their option. |
| `--output=label_kind`, `build` | Definitions stream by parts with `--order_output=no`. |
| `--output=streamed_proto`, `proto`, `jsonproto`, `xml` | Full definitions, rendered by the client. They stream by parts like `build`; both proto forms can be written piece by piece. Step 8. |
| `--output=graph`, `minrank`, `maxrank` | Bazel does not support `--order_output=no` for these. Not designed. |

### 6.5 Streaming the expansion (optional, step 7)

- **Per-package expressions.** The per-subpackage `QueryExpansion` keys can be marked as parts, and a snapshot can then include finished parts below an unfinished one. Their label sets are disjoint by package. The final label tree is merged and split again, so the client cannot skip by reference; it skips the labels whose package lies under a subpackage it printed. Built only if M7 shows that the wait before the expansion is done dominates cold queries over `//...`.
- **`deps` and other walks.** Not designed. Finished closure units below the roots could be published, but their label sets overlap, so the client would have to remove duplicates by label. Once closures are stored, the walk is expected to be short (E; gate of step 1). When they are not, the wait is package loading.

### 6.6 What the user's decision removed

| removed | why it existed |
|---|---|
| The ordered list of parts declared by the function (`ReportParts`), kept between runs | To know which parts form a prefix. A mark on the key type replaces it. |
| Prefix computation in the evaluator, and part indexes in snapshots | Output in label order had to be printed in final order. |
| The gate "output byte-identical with streaming on and off" | Only ordered output has one right byte sequence. The gate is now "the same set of lines". |
| Streaming of the definitions for `--order_output=deps` and `full` | Ordered. |
| A prefix of an unfinished part in a snapshot | Needed only for ordered streaming of the expansion. |

What stays: snapshots in events, the opt-in field of the action, objects without tags, and skipping printed subtrees by reference.

## 7. Storage exposure

Payloads are encrypted. What storage can read is the header of each object (its references, their heights and degrees), the tag keys (hashes), and the timing and volume of operations.

| new item | what it reveals | assessment |
|---|---|---|
| Tags of closure units: initial entry, graphlet, cut list, deep entry | The number of targets with dependencies in queried closures, and when queries run. Keys are hashed. | The same kind as the `analysis` tier, for more targets: queries reach targets that were never built. |
| Deep entries of closure units (D6 item 4) | Which closure entries lie directly below which: the shape of the target graph, without labels. | The exposure D6 accepts for configured targets, extended to the queried part of the target graph. A storage operator could match the shape against public repositories. |
| Node objects | The same adjacency, and each node's height up to the guard. | Nothing beyond the row above when the tier exists. With C1 alone (steps 1 and 2) the nodes are the only place it shows. |
| `TargetSetClosure` | How many chunks an operand set has: its size, roughly. | As the label B-trees of `QueryExpansion` today. |
| `TargetReverseDependencies` | The number and size of its objects: about the number of edges. One tag per universe and flag. | Low. |
| Snapshot objects | How many parts of a result are done at which time. No tag. | The same as the degree of the final result, plus timing. Events themselves are encrypted to the client. |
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
| QD9 | **Streaming by snapshots of finished parts**, pushed in execution events, asked for by a field of the action that never reaches a tag key. Parts are the dependencies of the requested key whose type is marked as a result part. The cached value does not change. |
| QD10 | **Only `--order_output=no` streams** (user's decision). Label order remains the default and is printed after completion, as today. |
| QD11 | **The expansion is streamed only for per-package expressions, only with `--order_output=no`, and only if M7 asks for it.** Walks are not streamed. |
| QD12 | **Queries tolerate cycles between targets, as Bazel's do.** Closure keys below which a cycle lies fail; the walk is told so and continues through `TargetDirectDependencies` for that part (§4.8). cquery and aquery report cycles as errors, as Bazel's do. |
| QD13 | **Every step has a gate against M1 to M9**, and the build gate of the fan-out review §6 must hold with equal counts after every step. |
| QD14 | **cquery and aquery reuse the three mechanisms** (§10) and are not designed here. |
| QD15 | **Closure keys read `Target`, the key builds read**, and not `TargetDirectDependencies`. A query after a build then adds only its closure entries per target (§4.7). |
| QD16 | **`QueryTargets` chunks become units only if the gate of §5.4 says so.** |
| QD17 | **The shape of the queried target graph may be visible to storage** (user's decision on question 4). |
| QD18 | **The `closure` tier lands together with the fan-out follow-up's frontier change**, so that every tag key changes once (user's decision on question 1). |
| QD19 | **A new query on an unchanged tree relies on the builder's memo first** (D8-style soft state). A stored whole-input entry for `TargetSetClosure` is added only if step 3's gate for that case fails with the memo (user's decision on question 3). |
| QD20 | **The height guard of 64 is provisional.** It is fixed only after node and entry heights are measured on a repository deeper than bb-storage. Until then no closure entry is written to a store that is meant to last (user's decision on question 8). |

## 9. Plan and gates

Bazel 9.3.3 only, with the distdir of `claude/refgraph-tools`. `bazel test //...` and `reformat` after every step. One commit per step.

**Common to every gate.**

- *Build gate:* the benchmark of the fan-out review §6 (cold, edit 1, edit 2, no-op of `//cmd/bb_storage`), candidate against the tree before the step, measured in the same session. Wall and CPU of each process at most control × 1.05 + 1. Resolves, tag writes and actions **equal** to the control, except in step 3, where tag keys change and counts must be equal after both trees start from empty storage.
- *Correctness:* for a fixed list of queries (Q1 to Q5, and one per operator in the unit tests), the label list is identical to the one of the implementation before the step.
- Three runs, the median for times, counts in every run. A failed threshold blocks the step. It is not a reason to change the threshold.

| step | what | gate |
|---|---|---|
| 0 | **Baseline.** Record M1 to M9 in §2.3. Add counters: restarts and labels decoded per `QueryExpansion` key, closure nodes read, cut edges followed, parts published. | M1 to M9 filled. Two runs of each agree within 5% on counts. |
| 1 | **`TargetClosure` (reading `Target`), node objects, the walk and its fallback for cycles, with the environment call that reports a dependency failed by a cycle; `deps(x)` and `deps(x, n)` on it**, as ordinary keys. For single-label and small operands the roots are requested directly. The old search stays behind `BONANZA_PROTO_QUERY_CLOSURE=0`. | Q1 cold: restarts of the `deps` key at most 2; wall and builder CPU at most M1 × 1.05 + 1; tag writes at most M1 + 100 (2 per closure key replace 2 per `TargetDirectDependencies` key). Q1 after a build (M8): tag writes at most 2.5 × N' + 100, and no package is loaded that the build loaded. Q4 after Q1: `Target*` keys computed 0, nodes read at most the nodes within 2 levels. Q1 walk with all closures present: at most N' + 10 object reads and under 2 s (E). No `TargetDirectDependencies` key is computed for Q1. Test T1: a chain of 300 targets completes, with node heights at most 68 and the same result as the old search. Test T2: on graphs with a cycle (a cycle of two, one of five, a cycle reachable from the root, a root on a cycle), `deps`, `deps(x, n)` and later `rdeps`, `allpaths` and `somepath` yield what the old search yields; `TargetDirectDependencies` is computed only for targets on a cycle or above one; the stored tags are identical between a single builder and `force`; after the cycle is removed, no `TargetDirectDependencies` key is computed. |
| 2 | **`TargetSetClosure`; `rdeps` by one walk.** | Q2 cold: wall, builder CPU and peak heap at most M6. Restarts of the `rdeps` key at most 2. `deps(//...)`: one root key per chunk, no key per label in the query key's dependencies. |
| 3 | **The `closure` tier.** Requires steps 1 to 6 of the fan-out review's plan. Adds the tier, and tests on the fan-out harness with a query-shaped graph. | Q4 after Q1 (M4): resolves outside the lower tiers at most 2 × root chunks + 50. With D8 on and the same builder: total resolves at most 100; if this fails, add the whole-input entry for `TargetSetClosure` and require at most 2 × root chunks + 100 without the memo (QD19). M5 (edit): closure keys computed at most the ancestors of the edited target + 1; resolves at most M5. Q1 cold: wall and CPU at most M1 × 1.05 + 1; tag writes at most step 1's + 2.5 × N' + 100; `uploadDeepEntries` at most 5% of builder CPU. Uncovered counter 0, largest deep entry height at most 192. Tests: P1, P2, P8 and P13 of the review with closure units; T5: a `QueryResult` whose closure roots are unchanged hits its finest entry after a `BUILD` edit elsewhere. If the cold thresholds fail, the tier is not merged and C1 stays. The tier is merged in the same change as the fan-out follow-up's frontier (QD18). Before it is merged for stores that last: Q1-like `deps` on a repository deeper than bb-storage, recording the largest node height, the number of `cut` edges, the uncovered counter and the largest entry height, and the guard fixed from those (QD20). |
| 4 | **`TargetReverseDependencies`; `rdeps` on it; `allpaths`, `somepath`.** | Second `rdeps(//..., y)` on the same tree: object reads at most 20 × (result + 10), no closure node read. First one: wall at most step 2's × 1.5. `allpaths(a, b)` equals `rdeps(deps(a), b)` on the test graphs. `somepath` is equal over 10 runs and under `force`. |
| 5 | **`same_pkg_direct_rdeps`, `loadfiles`, `buildfiles`.** | Results equal to Bazel 9.3.3 on bb-storage for three targets each (compared by hand or by script, labels made canonical). No new unit types. |
| 6 | **Streaming of definitions for `--order_output=no`.** The part mark on `QueryTargets.Key`, snapshots, `Action.stream_partial_outcomes`, the client. | Q5 and Q3 cold with `--order_output=no`: time to the first line at most (time until the expansion is done) + 2 s, against M7. The sorted output equals the ordered output, cold and warm, and no line is printed twice. Without the flag, the output and every count are equal to those before the step. Stored tag keys and the references they point to identical with streaming on and off (the review's P1 method). `ActionTagKeyData` unchanged by the new field. Builder CPU with streaming on at most off × 1.01 + 1. With every event dropped, the output is still complete. |
| 7 | **Streaming of per-package expansion for `--order_output=no`** (optional). | Built only if M7 shows more than half of cold Q3's wall time before the expansion is done. Then: first line within 5 s of the first finished package; other gates as step 6. |
| 8 | **`--order_output=deps`/`full`; proto outputs.** | Order equal over 10 runs and under `force`, and equal to Bazel 9.3.3's `--order_output=full` on bb-storage for Q1 and on a test graph with a cycle. `streamed_proto` parses with Bazel's `build.proto`. |
| 9 | **Fan-out run.** Q1 and Q2 under `force` (3 builders, 2 evaluators, batches of up to 64). | Completes. 0 mismatches against a single builder on the keys two single runs agree on. Duplication at most 1.05. Stored tags identical between off, collapsed and `force` (P1, P2). |
| 10 | **Scale.** The workspace generator of §5.4, shaped by the templates of the key-graph generator; variant A measured at N = 10^5 and 10^6. Variant B only if §5.4's condition holds. | §5.4. |

## 10. cquery and aquery (notes only)

- **cquery** asks about configured targets. `ConfiguredTarget` is already a unit of the `analysis` tier, and a cquery after a build finds them stored. The same three mechanisms apply: a closure node per configured target (key: label and configuration), built from the dependencies a `ConfiguredTarget` resolved; a tier above `analysis`; and results as parts. The cost is different in kind: a cold cquery analyses targets, which a cold query does not. A cycle between configured targets is an error, as in Bazel (§4.8), so its closure keys need no fallback.
- **aquery** lists the actions of configured targets. Its result is a concatenation per configured target, which is what parts stream. It adds no closure of its own.
- Both need a `ConfiguredTarget` to expose its direct configured dependencies. Whether its value does was not checked.

## 11. Open questions

Answered by the user, through the coordinating session:

- **4. Exposure of the target graph's shape** for everything that is queried: acceptable (QD17).
- **1. Frontier change:** the tier lands together with the fan-out follow-up's frontier change (QD18).
- **3. A new query on an unchanged tree:** the memo first; a stored entry for `TargetSetClosure` only if the gate fails without it (QD19).
- **8. The guard of 64:** measure a deeper repository first, then fix it (QD20).
- **9. `--order_output=no`** may print in an order that depends on scheduling, and ordered output need not stream (QD10, §6).

Answered here, for the user to confirm:

- **2. Cycles.** Bazel's `query` tolerates them and reports no error; cquery and aquery report them. The design now matches (§4.8, QD12). It needs one addition to the evaluation environment: a function can ask to be told that a dependency failed because of a cycle. Is that addition acceptable?
- **5. Tags for builds and queries.** The tags are the same for every key both use (§4.7). After the change of this revision, a query after a build adds 4 tags per target with dependencies with the tier, or 2 without it, where today it adds 2. Is 4 against 2 acceptable for the tier, given what it buys: no lookup per target for a new query, and delegation?
- **7. `QueryTargets` chunks as units.** The gate and the condition are in §5.4. Is the condition (2 GiB, or 25% of key states, at 10^6 targets under `force`) the right one?

Still open (numbers as in the first version):

6. **Very large results.** The walk holds its result in memory, as today. At 10^7 targets that is about a gigabyte in one builder. Should `deps` over very large sets be split by label range into separate keys, at the cost of walking once per range?
10. **Snapshots are objects without tags**, written only when the client asks. They hold nothing that the final result does not. Is writing objects that no entry refers to acceptable, or should snapshots be sent inline in events (bounded size, no storage, but lost if the event is dropped)?
11. **The scale generator** is not pushed. Step 10 needs its templates (§5.4). Will it be pushed, or should step 10 start with the fallback graph?

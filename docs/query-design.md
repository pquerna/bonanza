# Query design: efficient, fanned out, streamed (2026-12-12)

Design document. Docs only: nothing in this branch changes code. Base: `sstriker/20261211-proto-fanout` (`6c614db`). It builds on `docs/fanout-design-review.md` (branch `sstriker/20261212-fanout-design-review`) and uses its decisions D1 to D12 by number.

What was read: `pkg/model/analysis/query_result.go`, `query_expansion.go`, `query_targets.go`, `target_direct_dependencies.go`, `frontier.go`; `pkg/model/evaluation/fanout.go`, `environment.go` and the unblocking code of `recursive_computer.go`; `evaluation.pr`, `analysis.pr`, `remoteexecution.proto`; `pkg/bazelclient/commands/query/do_query.go` and `commands/build/evaluation.go`; `docs/proto-fanout.md`; the fan-out review.

Nothing was built or run. Each claim is marked **C** (confirmed by reading the code or a number in the documents above) or **E** (my estimate or argument). Every E that the plan depends on has a gate in §9.

**Numbers.** A parallel session is measuring today's query cost on bb-storage. Its numbers were not available when this was written. §2.3 lists the measurements the gates need (M1 to M9) with empty cells. The thresholds of §9 are written against those cells, so they need no change when the numbers arrive.

## 1. The four questions, in short

| question | answer |
|---|---|
| Does Bonanza support query? | **Yes, partly.** `bazel query` works, with `--output=label`, `label_kind`, `build` and `package`, and `--[no]implicit_deps`. Target patterns, set operations, `deps`, `rdeps`, `kind`, `filter`, `attr`, `labels`, `tests`, `some`, `siblings`, `visible` and a few internal operators (`tag`, `rules`, `executables`, `packages`) are evaluated. `somepath`, `allpaths`, `same_pkg_direct_rdeps`, `buildfiles` and `loadfiles` parse but return "not supported yet". There is no `--order_output`, no proto, XML or graph output, and no `cquery` or `aquery` (C). |
| Is it efficient? | **For patterns and per-target filters, yes. For `deps` and `rdeps`, no.** `//...`, set operations and filters are evaluated per package, merged as B-trees and never held in memory in full. `deps` is one breadth-first search inside one key that restarts once per level. `rdeps` does that twice and inverts the graph in memory. A different query on the same tree looks every target up again (§2). |
| Can it use fan-out the same way? | **Yes, with one new tier.** The expensive part of a cold query is loading packages, and `Package` and `CompiledBzlFile` are already units. The design adds per-target closure keys as units of a new `closure` tier, under the rules of D1, D5 and D6. Nothing else about fan-out changes (§5). |
| Can it stream results? | **Not today; yes with a small protocol addition.** The client waits for the whole `QueryResult` and then reads the result B-tree from storage. The design lets the builder publish snapshots of the finished part of the result in its execution events. Output in label order streams as a growing prefix, and the bytes printed are the same as without streaming. The cached value is unchanged (§6). |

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

- `TargetClosure(t)` requests `TargetDirectDependencies(t)`. For each dependency d it requests `TargetDirectDependencies(d)`, and `TargetClosure(d)` only if d has dependencies. Source files and other targets without dependencies become `leaf` edges and get no key of their own. All requests are made in one run, so a key restarts once (twice with the encoders).
- `TargetSetClosure(chunk)` requests `TargetClosure` for the labels in the chunk and `TargetSetClosure` for its child objects. The chunks come from the label B-trees that `QueryExpansion` already builds. Those are split by content, so the same set of labels gives the same chunks whatever expression produced it.
- **Height guard.** An edge refers to a child's node only if that node's height is at most `maximumClosureNodeHeight = 64`. Otherwise the edge is `cut`. The height of an object is a function of its content, so the guard is too. The constant shapes stored values and is global, like D6's 192. Node heights then stay below about 68 on any graph (E: 64, plus B-tree levels for wide targets and sets), which leaves D6's entries room (§5.2).
- **Cycles.** A cycle between targets becomes a cycle between `TargetClosure` keys. The evaluator reports it with the keys on the cycle, which is how Bazel reports it. Today's search does not notice cycles. This is a change of behaviour (open question 2).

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
- **Same tree, same builder.** D8's memo is keyed by the build identity, which two queries on one tree share. With it, a second query on a builder that has seen the tree needs no resolve for the lower tiers (E; gate in step 3). This is soft state. Whether the stateless case needs more is open question 3.
- **Cost of the tier.** Per target with dependencies: a cut list and a deep entry, in addition to the initial entry and the graphlet. That is about 2 more tag writes per unit, and a cut list as long as the packages in its closure. The `analysis` tier pays the same per configured target today. Step 3's gate bounds it.
- **The frontier hash changes**, because it is part of `ActionTagKeyData` (C: comment in `frontier.go`). Every tag key changes once, so the first build after the rollout is cold. The fan-out follow-up changes the frontier as well (D4). Both should land together (open question 1).
- **Builds are not affected otherwise.** No key of a build depends on a closure key, unless the build's own target expression uses `deps()`. The build gate requires equal counts (§7).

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
| A build's `ConfiguredTarget` units | not the closure: the target graph before configuration is another graph. Queries and builds share the loading tier only. |

### 4.6 The missing operators

| operator | with the design | step |
|---|---|---|
| `allpaths(a, b)` | Equal to `rdeps(deps(a), b)`: the nodes below a that reach b. One walk, or the index over the closure of a. | 4 |
| `somepath(a, b)` | A breadth-first walk from a that stops at b. The path must be a function of content, so that the value can be cached: the shortest path, ties broken by label. Its natural output order is path order, which needs `--order_output` (§6.4). Until then it prints in label order. | 4 |
| `same_pkg_direct_rdeps(x)` | Needs no closure. Per package: the `TargetDirectDependencies` of the package's targets, restricted to the package. A per-package key, like the per-package filters. | 5 |
| `loadfiles(x)` | The `.bzl` files loaded, directly or not, by the `BUILD` files of the packages of x. Load graphs are small and have no cycles, so option B fits: `BzlFileTransitiveLoads(label)` yields a sorted list, merged per package. Needs the load labels of a file from an existing key or a small new one (E: not checked which key exposes them). | 5 |
| `buildfiles(x)` | The `BUILD` files of the packages of x, plus `loadfiles(x)`, plus the `BUILD` files of the packages of those `.bzl` files. | 5 |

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

The coordinator evaluates `QueryExpansion` and `QueryTargets` itself. For a result of 10^7 targets with `--output=label_kind` it holds a `Target` key state per target. This is the review's open question 4 in another place (open question 7 here).

## 6. Recommended design: streaming

### 6.1 What can be streamed at all

| part of the work | in label order | without order |
|---|---|---|
| Expansion of per-package expressions (`//...`, `kind(x, //...)`) | A prefix: packages finish independently and are joined in label order | Any finished package |
| Expansion of `deps`, `rdeps`, paths | No. The set is known only at the end, and the walk is the short part once closures exist. | Not designed (§6.5) |
| Definitions (`label_kind`, `build`, later proto): one `QueryTargets` key per chunk of labels | A prefix of finished chunks | Any finished chunk |
| Reading and printing | Already incremental in the client | |

### 6.2 Why the builder must push

- A key's function runs again only when all its missing dependencies are done (C). `QueryResult` cannot look at half-finished work.
- Execution events may be dropped by the scheduler, and only the last one is kept (C: `ExecuteResponse.Executing.last_event`). A stream of deltas would lose data. A snapshot that replaces the previous one does not.
- Letting the client pull pieces with one action each is stateless, but every action is a new evaluation that validates the expansion again. That is quadratic in the number of pieces (E), unless the builder keeps state.

### 6.3 Mechanism: ordered parts and snapshots

1. **Declaring parts.** A new call in the evaluation environment, `ReportParts(keys)`. The function of a requested key names, in order, the dependencies whose values are the consecutive pieces of its own value. Unlike `ReportProgress`, the list is kept after the function returns `ErrMissingDependency`. It is soft state. `QueryResult` reports its `QueryTargets` keys in label order.
2. **Snapshots.** When the action asks for it, the evaluator checks on its progress tick, for each requested key with parts, which parts are evaluated and uploaded. If more are done than last time, it writes one object: the list of (part index, key reference, graphlet reference) for the finished parts, in part order. The entries have the shape of `EvaluatedKey`, so the client reads a part as it reads an outcome. The reference of the object goes into the event: `Progress.partial_outcomes` (index of the requested key, reference, parts done, parts in total).
3. **Opt-in.** `Action.stream_partial_outcomes`, a boolean. Like `fan_out`, it is scheduling data: not in `ActionTagKeyData`, not in any tag key, with no effect on what is stored. Builds do not set it and pay nothing.
4. **Client.** On each event it reads the snapshot and prints the parts it has not printed. In label order it prints only the unbroken prefix. With `--order_output=no` it prints any part and remembers part indexes. On completion it reads the final value as today and skips the subtrees it printed. It recognises them by object reference, because `buildQueryTargets` inserts the top-level nodes of the parts into the result as they are (C).
5. **Caching.** The value of `QueryResult` and its entries are exactly as today. When the whole-build entry hits there are no events, and the client prints the final value. In label order the printed bytes are the same in every case.
6. **Loss and expiry.** A snapshot object has no tag. If the client cannot read it, it ignores it and waits for the next one or the end. Nothing depends on a snapshot.
7. **Fan-out.** Parts are evaluated by the coordinator (§5.1), which sees them finish. If a part is ever a delegated unit, it finishes in the coordinator when it is resumed, so the same check works.

### 6.4 Bazel's flags

| flag | meaning here |
|---|---|
| `--order_output=auto` (default) | Label order, as today. Streams as a prefix. |
| `--order_output=no` | Any finished part is printed. Same set of lines, in an order that depends on scheduling. Only the output order depends on it; the stored value does not. |
| `--order_output=deps`, `full` | A topological order, ties broken by label, computed from the closure nodes of the result. Both flags mean the same here, because every stored value must be deterministic. It needs a list type that is ordered but not sorted, and a field in the `QueryResult` key. The order is known only after the expansion; the definitions then stream as a prefix. Step 8. |
| `--output=label`, `package` | No definitions are needed. Only the expansion can be streamed (§6.5). |
| `--output=label_kind`, `build` | Definitions stream by parts (step 6). |
| `--output=streamed_proto`, `proto`, `jsonproto`, `xml` | Full definitions, rendered by the client. They stream by parts like `build`. Both proto forms can be written piece by piece, since a repeated field is a concatenation of records. Step 8. |
| `--output=graph`, `minrank`, `maxrank` | Need edges or ranks of the result, which the closure nodes hold. Not designed. |

### 6.5 Streaming the expansion (optional, step 7)

For per-package expressions, `QueryExpansion` can report its per-subpackage keys as parts, and a snapshot of a requested key can include the finished prefix of an unfinished part. The client then prints labels (for `--output=label` and `package`) while packages are still loading. For `label_kind` and `build` it gains nothing, since the chunks that `QueryTargets` works on exist only when the expansion is done. This is built only if M7 shows that the wait before the expansion is done dominates cold queries over `//...`.

Streaming a `deps` walk as it goes is not designed. It would need the function to emit partial sets that are not values of keys, and the client to remove duplicates by label. Once closures are stored, the walk is expected to be short (E; gate of step 1).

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

The decision that matters is whether the shape of the target graph may be visible for everything that is queried, not only for what is built (open question 4). The alternative that hides it is option B, at the cost given in §3, or closure keys that hold labels only and no references, which brings back one key lookup per target.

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
| QD9 | **Streaming by snapshots of ordered parts**, pushed in execution events, asked for by a field of the action that never reaches a tag key. The cached value does not change. |
| QD10 | **Label order remains the default** and streams as a prefix with identical output. `--order_output=no` prints parts as they finish. |
| QD11 | **The expansion is streamed only for per-package expressions, and only if M7 asks for it.** Walks are not streamed. |
| QD12 | **A cycle between targets is an error** that names the cycle (pending open question 2). |
| QD13 | **Every step has a gate against M1 to M9**, and the build gate of the fan-out review §6 must hold with equal counts after every step. |
| QD14 | **cquery and aquery reuse the three mechanisms** (§10) and are not designed here. |

## 9. Plan and gates

Bazel 9.3.3 only, with the distdir of `claude/refgraph-tools`. `bazel test //...` and `reformat` after every step. One commit per step.

**Common to every gate.**

- *Build gate:* the benchmark of the fan-out review §6 (cold, edit 1, edit 2, no-op of `//cmd/bb_storage`), candidate against the tree before the step, measured in the same session. Wall and CPU of each process at most control × 1.05 + 1. Resolves, tag writes and actions **equal** to the control, except in step 3, where tag keys change and counts must be equal after both trees start from empty storage.
- *Correctness:* for a fixed list of queries (Q1 to Q5, and one per operator in the unit tests), the label list is identical to the one of the implementation before the step.
- Three runs, the median for times, counts in every run. A failed threshold blocks the step. It is not a reason to change the threshold.

| step | what | gate |
|---|---|---|
| 0 | **Baseline.** Record M1 to M9 in §2.3. Add counters: restarts and labels decoded per `QueryExpansion` key, closure nodes read, cut edges followed, parts published. | M1 to M9 filled. Two runs of each agree within 5% on counts. |
| 1 | **`TargetClosure`, node objects, the walk; `deps(x)` and `deps(x, n)` on it**, as ordinary keys. For single-label and small operands the roots are requested directly. The old search stays behind `BONANZA_PROTO_QUERY_CLOSURE=0`. | Q1 cold: restarts of the `deps` key at most 2; wall and builder CPU at most M1 × 1.05 + 1; tag writes at most M1 + 2.5 × N' (the new keys, at the measured cost per key). Q4 after Q1: `Target*` keys computed 0, nodes read at most the nodes within 2 levels. Q1 walk with all closures present: at most N' + 10 object reads and under 2 s (E). Test T1: a chain of 300 targets completes, with node heights at most 68 and the same result as the old search. Test T2: a cycle of targets fails and names the cycle. |
| 2 | **`TargetSetClosure`; `rdeps` by one walk.** | Q2 cold: wall, builder CPU and peak heap at most M6. Restarts of the `rdeps` key at most 2. `deps(//...)`: one root key per chunk, no key per label in the query key's dependencies. |
| 3 | **The `closure` tier.** Requires steps 1 to 6 of the fan-out review's plan. Adds the tier, and tests on the fan-out harness with a query-shaped graph. | Q4 after Q1 (M4): resolves outside the lower tiers at most 2 × root chunks + 50. With D8 on and the same builder: total resolves at most 100. M5 (edit): closure keys computed at most the ancestors of the edited target + 1; resolves at most M5. Q1 cold: wall and CPU at most M1 × 1.05 + 1; tag writes at most step 1's + 2 × N' + 100; `uploadDeepEntries` at most 5% of builder CPU. Uncovered counter 0, largest deep entry height at most 192. Tests: P1, P2, P8 and P13 of the review with closure units; T5: a `QueryResult` whose closure roots are unchanged hits its finest entry after a `BUILD` edit elsewhere. If the cold thresholds fail, the tier is not merged and C1 stays. |
| 4 | **`TargetReverseDependencies`; `rdeps` on it; `allpaths`, `somepath`.** | Second `rdeps(//..., y)` on the same tree: object reads at most 20 × (result + 10), no closure node read. First one: wall at most step 2's × 1.5. `allpaths(a, b)` equals `rdeps(deps(a), b)` on the test graphs. `somepath` is equal over 10 runs and under `force`. |
| 5 | **`same_pkg_direct_rdeps`, `loadfiles`, `buildfiles`.** | Results equal to Bazel 9.3.3 on bb-storage for three targets each (compared by hand or by script, labels made canonical). No new unit types. |
| 6 | **Streaming of definitions.** `ReportParts`, snapshots, `Action.stream_partial_outcomes`, the client, `--order_output=no`. | Q5 and Q3 cold: time to the first line at most (time until the expansion is done) + 2 s, against M7. Output in label order byte-identical with streaming on and off, cold and warm. Stored tag keys and the references they point to identical with streaming on and off (the review's P1 method). `ActionTagKeyData` unchanged by the new field. Builder CPU with streaming on at most off × 1.01 + 1. With every event dropped, the output is still complete. |
| 7 | **Streaming of per-package expansion** (optional). | Built only if M7 shows more than half of cold Q3's wall time before the expansion is done. Then: first line within 5 s of the first finished package; other gates as step 6. |
| 8 | **`--order_output=deps`/`full`; proto outputs.** | Order equal over 10 runs and under `force`. `streamed_proto` parses with Bazel's `build.proto`. |
| 9 | **Fan-out run.** Q1 and Q2 under `force` (3 builders, 2 evaluators, batches of up to 64). | Completes. 0 mismatches against a single builder on the keys two single runs agree on. Duplication at most 1.05. Stored tags identical between off, collapsed and `force` (P1, P2). |

## 10. cquery and aquery (notes only)

- **cquery** asks about configured targets. `ConfiguredTarget` is already a unit of the `analysis` tier, and a cquery after a build finds them stored. The same three mechanisms apply: a closure node per configured target (key: label and configuration), built from the dependencies a `ConfiguredTarget` resolved; a tier above `analysis`; and results as ordered parts. The cost is different in kind: a cold cquery analyses targets, which a cold query does not.
- **aquery** lists the actions of configured targets. Its result is a concatenation per configured target, which is what ordered parts stream. It adds no closure of its own.
- Both need a `ConfiguredTarget` to expose its direct configured dependencies. Whether its value does was not checked.

## 11. Open questions

1. **Frontier change.** The `closure` tier changes the frontier hash, and so every tag key, once. Should it land together with the fan-out follow-up's frontier change (D4), so that there is one cold build and not two?
2. **Cycles.** With closure keys, a cycle between targets fails the query and names the cycle, as Bazel does. Today's search ignores cycles. Is failing acceptable, or must `deps` keep working on graphs with cycles?
3. **A new query on an unchanged tree** costs the validation of the lower tiers unless the builder has D8's memo for that tree. Is soft state enough here? The stored alternative is a whole-input entry for `TargetSetClosure` only: one tag per root chunk per state of the inputs, which D1 removed for units in general.
4. **Exposure of the target graph's shape** for everything that is queried, not only what is built (§7). Acceptable, as it is for configured targets under D6?
5. **Tag volume.** The tier stores about 4 tags per target with dependencies, where today's `deps` stores about 2 per target (E). Step 3's gate allows it. Is that the right trade against 2 resolves per target on every new query?
6. **Very large results.** The walk holds its result in memory, as today. At 10^7 targets that is about a gigabyte in one builder. Should `deps` over very large sets be split by label range into separate keys, at the cost of walking once per range?
7. **Coordinator memory.** `QueryExpansion`, `QueryTargets` and `Target` are not units, so the coordinator holds their key states (§5.3). Should `QueryTargets` chunks become units at scale? That adds tags per chunk and detail level.
8. **The guard of 64** is chosen so that closure entries stay under D6's 192 on bb-storage. It is global once stored. Should it be fixed after step 1's measurement of depth on a second, deeper repository?
9. **`--order_output=no`** makes the order of printed lines depend on scheduling. Stored values do not. Is that within "results depend on content only", given that the user asks for it explicitly?
10. **Snapshots are objects without tags**, written only when the client asks. They hold nothing that the final result does not. Is writing objects that no entry refers to acceptable, or should snapshots be sent inline in events (bounded size, no storage, but lost if the event is dropped)?

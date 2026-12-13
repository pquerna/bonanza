# `--keep_going` for query (2026-12-13)

Design document, companion to `docs/query-design.md` (its QD24). Docs only: nothing in this branch changes code.

What was read: the evaluator's handling of failed dependencies (`pkg/model/evaluation/recursive_computer.go`, `environment.go`, `fanout.go`), `evaluation.pr`, the query functions and the client (`pkg/bazelclient/commands/query`, `logging/console_logger.go`, the flag definitions); `docs/query-measurements.md` (`ace4972`); and Bazel 9.0.0's sources: `site/en/run/scripts.md`, `site/en/query/guide.md`, `KeepGoingOption.java`, `AbstractBlazeQueryEnvironment.java`, `BlazeQueryEnvironment.java`, `QueryEnvironmentBasedCommand.java`, and for packages in error `PackageFactory.java`, `Packageoid.java`, `PackageErrorFunction.java`, `LabelVisitor.java` and `TargetEdgeErrorObserver.java` of the query package.

**Revision 5** takes in two results of the measuring session. Bazel 9.3.3 itself fails on `deps(//...)` of bb-storage, at a label in an unknown repository, and with `--keep_going` gives exit code 3 and 9,295 targets; that is now the reference of the K3 gate (§6). And Bonanza meets that error not as a failed package but as a label in an attribute that cannot be made canonical, which revision 4 did not cover: the table would have failed and taken its whole package with it. It is now an error per edge, recorded in the table (§4.4). Following from that, an error that a function derives from values it read no longer taints (§4.1, §4.3, KD21): only a request that failed does.

**Revision 4** records two decisions of the user. `PackageLoadError` (§4.12) is built, as the step right after the gate of `--keep_going`; it is now step K4, with its own gate. The rule for when stored failures are designed is confirmed, and the measurement behind it, now step K5, says what it can measure while there are no users (§6.1). Step numbers in this document follow this revision.

**Revision 3** checks the design against six findings of the session that fixed query bugs on bb-storage (§4.11). Three change the design: the errors of a partial result are carried in the values of `QueryExpansion` and `QueryResult`, and no longer in the action's result (§4.6, KD7); a restart or an error of the evaluator itself can never be tolerated (§4.2, KD16); and there is a way to store partial results that depends on content only, for errors raised while a `BUILD` file is evaluated (§4.12).

**Revision 2** records the user's answers to the open questions (§7), the check of Bazel's behaviour for a package that fails part of the way (§3.1, §4.10), and a measurement step before any design for storing failures (§6, now K5).

Nothing was built or run. Each claim is marked **C** (confirmed by reading the code, a document or a measurement) or **E** (my estimate or argument).

## 1. Summary

- Today one failing package fails the whole query, and nothing about the failure is stored. Three of the seven queries measured on bb-storage fail this way.
- With `--keep_going`, a query function can be told that something it asked for failed, and go on without it. The client prints the results it gets, the errors, Bazel's warning, and exits with 3.
- **Nothing that was computed with knowledge of a failure is stored.** Such values are returned to the client and forgotten. Everything else is stored as today. So stored entries stay functions of content, and a query that does not fail stores and costs exactly what it does today, with or without the flag.
- The flag travels in the action, not in any key. Results of queries without failures are shared between both modes.
- A package whose `BUILD` file raises an error is the exception: a second key yields that error as a value, so partial results that rest on it are stored (§4.12, step K4).
- Storing failures in general is not designed. Step K5 measures how often failing queries are repeated, to decide (§4.9).

## 2. Today

- A function that asks for a failed key fails as well (C: `getValueState` sets the dependency's error on the environment, `recursive_computer.go:1197-1207`). A key that is blocked on a failed key is failed without running (C: `gotFailedDependency`).
- Failures are not stored (C: `docs/proto-fanout.md` §4, "errors are not stored"; and measured). A failing query is evaluated again at every invocation: 1.6 to 5.6 s warm on bb-storage. `deps(//...)` took 334 s cold before it failed, with 254 s of builder CPU.
- The result of an action holds one failure: a status and the keys leading to it (C: `Result.Failure`).
- The client parses `--keep_going` (C: flag definitions) and no query code reads it. On any failure it exits with 1 (C: `console_logger.go:52`).
- The failures measured on bb-storage:

| query | failure | cause |
|---|---|---|
| `deps(//...)`, `rdeps(//..., x)`, `deps(//cmd/...) except deps(//pkg/...)` | `native.alias() got unexpected keyword argument 'target_compatible_with'` in the distroless repository's `BUILD.bazel` | The container targets reach a package that Bonanza's `alias()` cannot load. |
| `deps(U)` with implicit dependencies | `fail()` from a removed rule in `@@bazel_tools+//src/tools/launcher` | The implicit dependencies of `go_test` reach the Windows launcher. |
| `deps(//... except filter("_container", //cmd/...))` | `package()` called after a rule, in a `BUILD` file that gazelle generated for `com_github_google_safeopen`; and, once the other failures are fixed, `invalid label @@[unknown repo 'go_sys' requested from ...]//unix` in an attribute of a target of that package | The measuring session reports that the second one is genuine: the upstream `BUILD` file of safeopen refers to a repository `go_sys` that does not exist, and Bazel 9.3.3 fails on it as well, reporting a missing package of the unknown repository. |

Each is one package out of about 1,200. `--keep_going` does not repair these packages. It makes the rest of the answer available.

## 3. What Bazel does (C, Bazel 9.0.0)

- The flag (`KeepGoingOption.java`): "Continue as much as possible after an error. While the target that failed and those that depend on it cannot be analyzed, other prerequisites of these targets can be."
- The query guide: "To execute a query while ignoring errors such as missing targets, use the `--keep_going` flag."
- Without the flag, an error ends the query: `Evaluation of query "..." failed`, or `... failed due to BUILD file errors` (`AbstractBlazeQueryEnvironment.java`). No results are reported as valid.
- With the flag, errors are reported as they are found, evaluation continues, and at the end Bazel warns: `--keep_going specified, ignoring errors. Results may be inaccurate`. The command result is `PARTIAL_ANALYSIS_FAILURE` (`QueryEnvironmentBasedCommand.java`).
- Exit codes (`scripts.md`, "For `bazel query`"): "`3` - Partial success, but the query encountered 1 or more errors in the input BUILD file set and therefore the results of the operation are not 100% reliable. This is likely due to a `--keep_going` option on the command line." and "`7` - Command failure." `0` is success and `2` a command line problem, for all commands.
### 3.1 A package whose `BUILD` file fails part of the way (C, Bazel 9.0.0 source; Bazel was not run)

- **The package is kept, marked as in error.** When the evaluation of a `BUILD` file throws, `PackageFactory` reports the error and calls `setContainsErrors()` on the package under construction. It does not discard the package (`PackageFactory.java`, the `catch (EvalException ex)` around `Starlark.execFileProgram`). The package is then finished with the targets that were defined before the error.
- **What the mark means** (`Packageoid.containsErrors`): "If a packageoid contains errors, it may be incomplete and its contents should not be relied upon for critical operations. All rules in such a packageoid will have their `Rule#containsErrors()` flag set to true."
- **Keep-going callers get the package; others get an error.** `PackageErrorFunction` exists for a caller that wishes "to ignore the Skyframe error from a `PackageValue` in keep_going mode, but to shut down the build in nokeep_going mode", for a package "that loaded, but was in error".
- **Query visits the targets of such a package and records an error.** The visitor of the transitive closure calls `node(target)` for every target it visits, and `TargetEdgeErrorObserver.node` sets its error flag if the target's package contains errors, or the rule does. The target is part of the visited graph. A label that cannot be resolved at all goes through `missingEdge`, which also sets the flag; that edge has no target. After the visit, `BlazeQueryEnvironment` reports "errors were encountered while computing transitive closure", which ends the query without `--keep_going` and is an event with it.

So with `--keep_going`, Bazel's query includes the targets that a failing `BUILD` file defined before its error, reports the package's error, warns, and exits with 3. Targets that would have been defined after the error are missing, and a reference to one of them is a missing target.

## 4. Design

### 4.1 Two things a function may do about a failure

Both are new calls in the evaluation environment. Both do nothing new unless the action has `keep_going` set (§4.5).

1. **A tolerant request.** For a getter `GetXValue` there is a form that also says "this key failed". Without `keep_going` it behaves as the getter does today: the function fails. With `keep_going`, and if the failure is one that may be tolerated (§4.2), the failure is recorded for the action, the calling key is marked *tainted*, and the function is told and continues.
2. **A tolerated error of its own.** A function that finds an error in its input (a label names a target that its package does not have; a table lists a label that could not be resolved) reports it through the environment. Without `keep_going` the call hands the error back and the function returns it, as today. With `keep_going` the error is added to the errors of the function's value (§4.6), and the function continues without that element. **The key is not tainted**: the error is derived from values the function read, so its recorded dependencies determine it, and when one of them changes the entry misses.

This is the addition that `docs/query-design.md` §4.8 describes for cycles, in general form. It has one more rule there: a failure caused by a cycle does not taint, because what the observer reads in its place (the direct dependencies of the targets on the cycle) determines the cycle. That rule is the exception. §4.3 says why everything else taints.

### 4.2 Which failures may be tolerated

- **Tolerated:** errors that a function returned about its input. Starlark errors, `fail()`, unsupported arguments, a missing target or package.
- **Never tolerated:** failures of the machinery. A cancelled context; storage, scheduler or worker errors with the gRPC codes `Canceled`, `DeadlineExceeded`, `Unavailable`, `ResourceExhausted`, `Aborted`, `Internal`, `DataLoss`, `Unauthenticated` and `PermissionDenied`. These fail the query in both modes, so that a result is never silently short because of an outage.
- **Never tolerated: a restart.** `ErrMissingDependency` is not a failure. The tolerant request returns "not there yet" for a key that is not evaluated, exactly as the getter does, and the function must return `ErrMissingDependency`. The call that reports an own error refuses `ErrMissingDependency` and any error that wraps it.
- **Never tolerated: errors the evaluator raises about itself.** The leak check, a function that returned a value while a dependency was missing, a panic. They get the code `Internal`. This matters because the leak check turns a restart into a failure: when a function leaks references on the path that returns `ErrMissingDependency`, the key fails with "leaked N metadata values after failing with error: ..." (C: `leak_checking_computer.go:50`; the inner error is formatted with `%v`, so it no longer is `ErrMissingDependency`). Such a failure was found and fixed in `rule()` (branch `sstriker/20261213-rule-patcher-leak`, `fc4ad4c`). With `--keep_going` it would have been tolerated, and a package that loads after one more restart would have been left out without anyone seeing a bug.
- Errors of functions are plain Go errors today and carry no class (C: they become code `Unknown` when converted to a status, `executor.go`). The rule is therefore a list of codes that are not tolerated, and everything else is (KD11). This may be generous, because nothing tainted is stored: a wrongly tolerated failure costs one inaccurate answer, with a warning, and leaves nothing behind. Storing failures would need the opposite, an explicit mark on errors that are functions of content (§4.9).

### 4.3 Partial results, and what is stored

- **A partial result** is a value with errors: what a function returns after it was told of a failure or found an error in what it read. It is the value it would have returned if the failed element had not been there. For a pattern, the targets of the packages that loaded. For `deps`, the closure without the targets of failed packages and without missing targets.
- **Only a failed request taints.** A key is tainted when a tolerant request told its function that a key failed, since that key has no value to depend on. A key that reports an error of its own, or that reads a value holding errors, is not tainted, and is stored with its errors.
- **A tainted key is not stored.** No initial entry, no graphlet, no deep entry, no tag. Its value and the objects it refers to are uploaded as far as the client needs them to read the outcome, as the outcomes of every action are today.
- **Taint spreads upwards.** A key that reads the value of a tainted key is tainted. `QueryResult` of a query that met a failed key is therefore not stored. `QueryResult` of a query whose only errors are derived from values is stored, errors included, and a repeat costs one resolve.
- **A stored value with errors is found in both modes.** Without `--keep_going` the client then prints the errors and no results, and exits with 7 (§4.6).
- **Everything else is stored as today**: every package that loaded, every table, every subexpression that met no failure.
- **A stored entry whose dependency now fails is not used.** If the lookup of a key finds that a dependency failed, the key is computed, so that its function can tolerate the failure. Today it is failed without running.

Why tainted values cannot be stored, even when the failure is a function of content: an entry is found again through the values of the dependencies it recorded. A failed dependency has no value. An entry stored for the observer would name only the dependencies that succeeded, and would still be found after the failing `BUILD` file is repaired. The repaired package would be missing from the answer until something else changed. Not storing is the only choice that is sound without storing failures themselves.

Against the principles:

| principle | how it holds |
|---|---|
| Results and stored entries depend on content only | Stored entries are those of keys that saw no failure; they are the same in both modes and whatever else failed. Tainted values are never stored. The printed partial result is a function of content if the failures are; if a tolerated failure is transient, one answer is short, carries the warning, and nothing keeps it. |
| Global key shape | No key gets a new field. The flag is in the action, outside `ActionTagKeyData`. The values of `QueryExpansion` and `QueryResult` get a field for errors, by key type and for everyone. It is empty in the value of every query without errors, so existing entries and the entries of such queries are unchanged. Values with errors are stored only when every error in them is derived from a value (§4.3). |
| No build-ordering concepts | A function is told of a failure through the same request it would make for the value. Which keys are tainted follows from the dependency graph, not from the order of evaluation. The errors of a value are a sorted set that is a function of the expression and the tree (§4.6). |
| Stateless | Nothing is remembered between invocations about failures. |
| Maximum sharing | A query without failures has one set of entries for both modes. A query with a failure shares everything below the tainted keys. |

### 4.4 Where queries tolerate

With the tables of `docs/query-design.md` §4.0 (QD21). The same sites exist on today's path, with `TargetDirectDependencies` and `Target` in place of the table and the package.

| site | request | on failure, with `keep_going` |
|---|---|---|
| Pattern expansion, one package (`//p:all`, and each package of `//p/...`) | `PackageTargets(p)` | The package contributes no targets. The keys of the directories above it are tainted; their siblings are stored. |
| The search (`deps`, `rdeps`, `allpaths`, `somepath`) | `PackageDependencies(p)` | The labels in p that the search reached are left out, and nothing is followed from them. |
| The search, a label that its package does not define | own error | The label is left out. Not tainted. |
| An attribute that holds a label which cannot be made canonical, because its repository is unknown | Recorded by the table of the package, per target, as an unresolved dependency with its text and message. The table does not fail. The search reports it as an own error when it reaches that target. | That one edge is not followed. The target stays in the result, and its other edges are followed. Not tainted. |
| A target pattern that names a missing package or target | own error | The pattern contributes nothing. Not tainted, if the package loaded; a package that failed is the first row. |
| `kind`, `attr`, `labels`, `visible`, definitions for output | `Package(p)` | Cannot arise from a failed package: its labels never reach these. A label left out earlier is not there to be asked about. |
| The root module's repository mapping, the encoders, the build specification | not tolerant | These fail the query in both modes. Nothing useful can be printed without them. |

Consequences that the warning covers, as in Bazel:

- A set difference `a - b` may contain too much if part of b failed. `rdeps` and `allpaths` may contain too little.
- A target that depends on a failed package is itself reported. What is missing is the failed package's targets and whatever is reachable only through them.

**Why the unresolved label is recorded in the table.** Today the conversion of such a label fails the whole computation of a target's dependencies (C: `canonicalizeResolvedQueryLabel`, used by `TargetDirectDependencies`). In a table that would fail every target of the package for one bad edge, where Bazel loses one edge: it reports a missing package of the unknown repository and keeps the target. So `TargetDependencies` in the table gets `unresolved_dependencies`: (label text, message), sorted. This is a function of the package's value, like the rest of the table, and it is the same with and without `keep_going`. Without the flag, the search fails when it reaches such a target, with the message of today.

A table depends on its package and on the rule definitions it uses. If either fails, the table fails; the table's function does not tolerate. Tolerance sits in the query functions only, so that taint starts as high in the graph as possible and everything below stays stored.

### 4.5 The flag

- `Action.keep_going`, a boolean, set by the client from `--keep_going`. It is not part of `ActionTagKeyData` and not of any key, like `fan_out`. A test pins that, as `TestFanOutNotInTagKey` does for `fan_out`.
- Without it, every code path is today's: the two calls of §4.1 behave as a plain getter and a returned error. A failing query fails at the first failure it meets, with the message and the key trace of today.
- With it, and no failure, the evaluation is the same as without it, entry for entry.
- Fan-out: a task action carries the flag of the build it belongs to. A failed unit reaches the tasks that need it through `FanOut.failed_keys`, as today, and the function that asked for it is told there. Tainted keys are query keys, which are not units, so no task waits for an entry that is never stored. A tainted unit, should one ever exist, is computed again by whoever needs it (C: `ResumeWaitingKey` computes locally on a miss).

### 4.6 What the client receives and prints

- **Errors are part of the value.** `QueryExpansion.Value` and `QueryResult.Value` get `errors`: a list of (subject, message), where the subject is the package or label that was left out. It is sorted by subject and has no duplicates. Every operator passes on the union of the errors of its operands and adds its own. The search adds one per failed package and one per missing target it met, when it is done; that the search is one key that finds them over many restarts does not matter, because the set is built from what it left out, not from the order in which it found it.
- **Why in the value and not beside it.** A set operation over partial operands is then well defined: its labels are the operation over the operands' labels, and its errors are the union of theirs, whatever was computed in this action and whatever came from storage. A list kept beside the values, per action, would be right only because tainted keys are always computed again; it would be wrong the day a value with errors is stored (§4.12).
- **The message** is the failure's text with the keys leading to it, as failures are rendered today. It is a function of content when the failure is.
- `Result.failure` stays unset if the requested keys were evaluated. The client reads the errors from the value of `QueryResult`. It prints the first 100 and the total count.
- **Output with `--keep_going` and failures.** Results on stdout, in the format and order asked for. On stderr one `ERROR:` line per error of the value (at most 100, then the count), then Bazel's line: `WARNING: --keep_going specified, ignoring errors. Results may be inaccurate`. Exit code 3.
- **Output without `--keep_going` and a failure.** As today, and then `ERROR: Evaluation of query "..." failed`. No results. Exit code 7, where today it is 1.
- **No failures.** Exit code 0 in both modes.
- **Failures of the machinery.** Unchanged: exit code 1.

### 4.7 Streaming

With `--order_output=no`, parts are printed before the end (`docs/query-design.md` §6). A part is a value that was stored, so it saw no failure, and printing it early is right in either mode when the query succeeds or is partial.

Without `--keep_going`, a failure found late would come after results were printed. Bazel reports no results as valid in that case. So: the client asks for early parts only when `--keep_going` is set as well; without it, `--order_output=no` prints at the end (KD9).

### 4.8 Storage exposure

Nothing new is stored. A query with a failure writes fewer tags than the same query without one. The errors are in the values of tainted keys, which are returned to the client and not stored. With §4.12, values with errors would be stored: their payload is encrypted like any value, and storage would see one more key type and its tags.

### 4.9 Not in this step: storing failures

A failing query is evaluated again every time: the failed keys, and the tainted keys above them. On bb-storage that is seconds. It is minutes if the failing key is a repository rule on a worker.

Storing a failure as the outcome of a key, with the dependencies it read, would let it be found like a value. Tainted keys could then be stored as well, because the failure they saw would have a value to be keyed by, and the staleness of §4.3 would be gone. It would also make failing queries and failing builds without `--keep_going` cheap to repeat.

It needs three things this step avoids: a new kind of stored outcome; an explicit mark on errors that are functions of content, since a stored transient failure would stick; and a decision for builds, whose failures would be stored too. Whether to design it is decided by the measurement of step K5 and the rule of KD19.

### 4.10 Known limitation: a package that fails part of the way

Bazel keeps the targets defined before the error (§3.1). Here `Package(p)` fails as a whole, so with `--keep_going` the package contributes no targets, and what is reachable only through them is missing too. The user accepted this for now, and ruled out changing the `Package` value that builds read for it.

| | Bazel 9.0.0 | this design |
|---|---|---|
| Targets defined before the error | in the result | left out |
| The error | reported; the package is marked as in error | reported, with the package named |
| Targets after the error | missing | missing |
| Warning and exit code | Bazel's warning, 3 | the same |

Step K4 removes this difference (§4.12, KD18). Until it is built, the difference shows only in packages that fail, and the output says which those are. For the failures measured on bb-storage it is small: the distroless and launcher packages are leaves of the queries that reach them.

**A possible later fix that leaves `Package` alone.** A second key, requested only after `Package(p)` has failed and only with `keep_going`: it evaluates the `BUILD` file again and yields the targets defined before the error, together with the error. Its value is a function of the file and what it loads, error included, so it can be stored, and a key that reads it is not tainted by doing so. It costs a second evaluation of failing packages only. Builds never request it. This became `PackageLoadError` (§4.12), step K4.

### 4.11 Check against findings from fixing query bugs on bb-storage

Six findings of the session that fixed the failures of `docs/query-measurements.md`, each checked against this design.

| # | finding | result |
|---|---|---|
| 1 | Every failure seen was a package that fails to load deep in the closure, often in a branch that a build never takes: the Windows launcher, the distroless alias, packages generated by gazelle's `go_deps`. Partial results must work at the grain of a target and its dependencies. | **Covered, no change.** The search tolerates the failure of the table of a package it reaches (§4.4), at any depth, and goes on with every other label of that level. On today's path, before the tables, the same site is the request for `TargetDirectDependencies` of each label. The grain is the package, because that is what fails: all three failures are raised while a `BUILD` file is evaluated. |
| 2 | `rdeps(//..., x)` and the `except` queries failed completely, although the failing part cannot affect the result. | **They complete, with exit code 3, not 0** (KD17). That the failure cannot matter is not provable in general: the targets of a package that did not load are unknown, and one of them could depend on x, or be in one operand of a difference and not in the other. Bazel sets its error state for any error met and returns the partial exit code (§3). T12 covers it. |
| 3 | A partial result with its errors should be cacheable like a success: the first failure took 334 s, repeats 1.6 to 5.6 s, a success 0.3 s. | **A content-only way exists for the failures seen** (§4.12). The taint rule stays for everything else. The user decided to build it, right after the gate of `--keep_going` (KD18, step K4). |
| 4 | `deps` is one key, so errors show at its end. The value must carry the set of errors deterministically, or set operations over partial operands are ill defined. | **Amended** (§4.6, KD7). Revision 2 kept the failures beside the values, in the action's result. That was deterministic only because tainted keys are computed again each time. The errors are now a sorted set in the value, united by every operator. |
| 5 | A leak in `rule()` turned a restart into a hard error through the leak check. `--keep_going` would have swallowed it. | **Amended** (§4.2, KD16, T10, T11). A restart can never be reported as tolerated, and errors of the evaluator itself are never tolerated. |
| 6 | With all fixes, `deps(//...)` on bb-storage still fails in the package gazelle generated for `com_github_google_safeopen`. | **Resolved by the measuring session, and it changed the design.** The remaining failure is genuine: a label into an unknown repository `go_sys`. Bazel 9.3.3 fails there too, and with `--keep_going` exits with 3 and 9,295 targets. Bonanza meets it as a label in an attribute that cannot be made canonical. Revision 4 had no site for that; §4.4 now has one, per edge. |

### 4.12 Storing partial results without storing failures: `PackageLoadError`

**The obstacle** (§4.3): an entry is found through the values of the dependencies it recorded, and a failed key has no value. So a key that was told of a failure is not stored.

**The rule behind the cycle exception, stated generally:** a key may observe a failure and still be stored if the dependencies it records determine that failure. For a cycle, those are the direct dependencies of the targets on it. For a failed package, there is nothing of that kind today.

**What supplies it.** A key `PackageLoadError(p)`, requested by a query function only after the table or the targets of p failed, and only with `keep_going`:

- It evaluates the `BUILD` file of p as `Package` does. If the evaluation raises an error, its value is that error, and the targets defined before it. If the evaluation succeeds, its value says so.
- It reads what `Package` reads: the file, the `.bzl` files it loads, the repository's contents. These are recorded as its dependencies, and they all succeeded, or it fails like any key. So its value is a function of content, error included, and it is stored like any value.
- A query function that was told the package failed, and then reads a `PackageLoadError(p)` that holds an error, is **not tainted**. Its recorded dependency on that value determines the failure: `Package(p)` and `PackageLoadError(p)` evaluate the same file from the same inputs, so one fails exactly when the other holds an error. When the file is repaired, the value changes, the entry of the query function misses, and it asks for the package again.
- If `PackageLoadError(p)` holds no error, or fails itself, the failure of the package came from something else: a `.bzl` file that does not compile, a repository that could not be fetched, the machinery. Then the taint rule of §4.3 applies as before.

**What it gives.**

- The three failures measured on bb-storage are all errors raised while a `BUILD` file is evaluated (an unsupported argument of `alias()`, `fail()` from a macro, `package()` after a rule). All three become stored partial results. A repeat is then one resolve, like a success.
- The targets defined before the error can be included, which is what Bazel does (§3.1). That removes the limitation of §4.10 at the same time. `Package` is not changed.
- Values with errors are stored. That is why the errors are in the values (KD7).

**What it costs.** A second evaluation of each failing package, once per state of its inputs. A new key type, used by queries only. Stored values of `QueryExpansion` and `QueryResult` with a non-empty error set.

**How it relates to the decision not to store failures.** That decision was about storing the failure of any key as its outcome, which needs a mark for errors that are functions of content and affects builds. This stores no failure. It stores the value of a key that succeeded and whose value describes an error. It needs no mark, because only an error raised inside that key's own function is ever in its value. The user decided to build it: step K4, right after the gate of K3.

## 5. Decisions

| # | decision |
|---|---|
| KD1 | **A function can be told that a request failed, and can report an error of its own as tolerated.** Both only when the action has `keep_going`. Otherwise both behave as today. |
| KD2 | **A key that was told that a request failed is tainted, and so is every key that reads it. Tainted keys are not stored.** The exceptions are a failure by a cycle, under the rule of `docs/query-design.md` §4.8, and a package whose error `PackageLoadError` holds (KD18). Errors derived from values do not taint (KD21). |
| KD3 | **A stored entry whose dependency fails is not used with `keep_going`;** the key is computed. |
| KD4 | **Failures of the machinery are never tolerated.** They are recognised by a list of status codes (§4.2). |
| KD5 | **The flag is a field of the action, outside every key.** Queries without failures share all entries between modes. |
| KD6 | **Tolerance is in the query functions only**, at the sites of §4.4. Tables, packages and other shared keys fail as today. |
| KD7 | **The errors of a partial result are carried in the values** of `QueryExpansion` and `QueryResult`, as a sorted set that every operator unites. A value with errors is stored unless its key is tainted. (Revision 3; it replaces the list in the action's result.) |
| KD8 | **Bazel's reporting:** its warning line, exit code 3 for a partial result, 7 for a failed query. Failures of the machinery keep today's exit code 1. Other commands are unchanged. (Confirmed by the user.) |
| KD9 | **Early parts are printed only with `--keep_going`.** A failed query prints no results, as in Bazel. (Confirmed by the user.) |
| KD10 | **Failures are not stored.** Whether to design that is decided by the measurement of step K5 and the rule of KD19. |
| KD11 | **Every error that is not on the list of machinery codes is tolerated** (confirmed by the user). Tainted results are never stored, so a tolerated transient failure affects only that run's output, which carries the warning. |
| KD12 | **Until step K4, a package that fails part of the way contributes no targets** (§4.10). The `Package` value that builds read is not changed for this, then or later. Bazel keeps the targets defined before the error; step K4 does the same. |
| KD13 | **At most 100 failures are reported, with the total count** (confirmed by the user). The client applies the limit when it prints. |
| KD14 | **This comes after the tables** of `docs/query-design.md` (QD21). |
| KD16 | **A restart is never a failure, and an error the evaluator raises about itself is never tolerated.** Both are checked by tests that fail if a restart is reported as tolerated (T10, T11). |
| KD17 | **A query with a tolerated failure exits with 3, wherever in the expression the failure lies.** The design does not try to prove that a failure cannot affect the result. Bazel does not either. |
| KD18 | **`PackageLoadError(p)` is built, as step K4, right after the gate of K3** (user's decision). A query function that reads an error from it is not tainted, so partial results that rest on errors of `BUILD` evaluation are stored, and the targets defined before the error are in the result. |
| KD19 | **Stored failures are designed if repeats of failing queries take more than 10% of query CPU, or if any repeated failing query takes more than 60 s** (confirmed by the user). Step K5 supplies the numbers. |
| KD20 | **A modelled crossing of the CI line may start the design of stored failures. Building them waits for numbers:** counters of a cluster past the threshold of §6.1 (1,000 query actions from at least three clients), or the result of the replay (user's decision). |
| KD21 | **Only a failed request taints.** An error that a function derives from values it read is part of its value and is stored with it. A run without `--keep_going` that finds such a value prints its errors and no results, and exits with 7. (Revision 5; revision 4 tainted these as well. Confirmed by the user.) |
| KD22 | **A label in an attribute that cannot be made canonical is an error of that edge.** The table records it; the target and its other edges stay. |
| KD23 | **The reference for the gate of K3 on bb-storage is Bazel 9.3.3 with `--keep_going`:** the same labels and the same exit code. |
| KD15 | **`--keep_going` for builds is a follow-up**, on the same two calls, to be designed only after the query version has passed its gate. It is not started here. |

## 6. Plan and gate

After step 1 of `docs/query-design.md` §9 (the tables), because the sites of §4.4 are those of the tables (KD14). One commit per step; `bazel test //...` and `reformat` after each.

| step | what |
|---|---|
| K1 | Evaluator: `Action.keep_going`; the tolerant request and the tolerated own error; taint and its spread; no upload for tainted keys; computing a key whose dependency failed during lookup; the list of codes and the code `Internal` for the evaluator's own errors; the refusal of `ErrMissingDependency` as a tolerated error. |
| K2 | Query functions: the sites of §4.4, the unresolved dependencies in the table, and the `errors` field of the values with its union in every operator. Client: the flag, the output of §4.6, exit codes 3 and 7, and KD9. |
| K3 | The gate below, recorded in this document. |
| K4 | **`PackageLoadError`** (§4.12, KD18). The key; the query sites of §4.4 ask for it after a package failed; no taint when it holds an error; the targets before the error enter the result. Gate: §6.2. |
| K5 | **Measure how often failing queries are repeated** (§6.1), and apply the rule of KD19. |
| later | `--keep_going` for builds (KD15), after K3 has passed. |

**Tests (K1, K2), on the harness of the evaluation package and with mocks of the query functions:**

| # | test | proves |
|---|---|---|
| T1 | A graph where one low key fails. Without the flag: the same failure and key trace as before the change. With it: the requested key has a value; the tags stored are exactly those of the keys with no failed key below them. | KD1, KD2 |
| T2 | Staleness: run with the flag while a key fails; make it succeed; run again. The result and the stored tags equal those of a run on empty storage. Then make it fail again: the partial result returns, and no entry of the complete run is used for a tainted key. | KD2, KD3 |
| T3 | The same graph without failures, with and without the flag: tag keys and the references they point to are identical, and so are evaluations, resolves and tag writes. A run with the flag after a run without it resolves one tag. | KD5, no regression |
| T4 | `ActionTagKeyData` and every tag key are unchanged by `keep_going`. | KD5 |
| T5 | A dependency failing with each code of the list fails the requested key with the flag set. A plain error is tolerated. | KD4 |
| T6 | Single builder against `force` with 2 and 4 evaluators: the same value, errors included, and the same stored tags. | Content only; fan-out |
| T7 | 150 failing packages: the value holds 150 errors, sorted; the client prints the first 100 and the count 150; the same on every run. | KD7, KD13 |
| T8 | Each site of §4.4 with a mock: what is left out, and that siblings are stored. A set difference and an `rdeps` over a failed package give the documented result. | KD6 |
| T10 | A function that returns `ErrMissingDependency` on its first run and a value on its second, requested through the tolerant request with the flag set: the caller gets the value, no error is recorded and nothing is tainted. The same with a function that leaks a reference on the restart path, with the leak check on: the query fails with exit code 1 and is not partial. | KD16 |
| T11 | Reporting `ErrMissingDependency`, or an error that wraps it, as an own tolerated error panics. A counter of tolerated failures by code shows none with `Internal`. | KD16 |
| T12 | `a - b`, `a ^ b` and `rdeps(u, x)` where one package fails under b, under a, and under u: the labels are the operation over the partial operands, the errors are the union, and the exit code is 3 in every case, also where the failed package cannot hold a result. | KD7, KD17 |
| T13 | A package with three targets, one of which has an attribute with a label into an unknown repository, and two other dependencies. `PackageDependencies` of the package succeeds and lists the unresolved label. `deps` of that target with the flag: the target and its two other dependencies are in the result, one error names the label, exit code 3; the value is stored with its error, and a repeat resolves one tag. Without the flag: the query fails with today's message, exit code 7. After the label is corrected: the stored value is not used, and the result has no error. | KD21, KD22 |
| T14 | A query whose only errors are derived from values, run with the flag and then without it: the second run resolves one tag, prints the errors and no results, and exits with 7. | KD21, §4.3 |
| T9 | Client: exit codes 0, 3 and 7 and the lines on stderr, for a query without failures, with a tolerated failure, and with a failure without the flag. | KD8 |

**Benchmark gate (K3).** Machine, cluster, tree and scripts of `docs/query-measurements.md`. Candidate against the tree before K1, in the same session. Three runs; medians for times; counts in every run.

*Queries that do not fail* (`deps(//cmd/bb_storage)`, `deps(U)`, `rdeps(U, //pkg/blobstore:blobstore)`, `kind(go_library, deps(//cmd/bb_storage))`, `deps(//cmd/bb_storage, 2)`, `//...`), each without the flag and with it:

| metric | threshold |
|---|---|
| Keys, resolves, tag writes: cold, repeat, after the edit, as a new query | within 0.5% of the control; the repeat at 1 resolve |
| Stored tag keys and the references they point to, flag against no flag | identical |
| Wall and CPU of each process | at most control × 1.05 + 1; cold × 1.10 |
| A run with the flag after a run without it, and the reverse | 1 resolve |
| The build gate of `docs/query-design.md` §9 | holds, with counts within 0.5% |

*Queries that fail today*, with the measured values of the tree the measurements used:

| query | without the flag | with the flag |
|---|---|---|
| `deps(//...)` (cold failure after 334 s; warm 2.6 s) | The same error text and key trace. Exit code 7. Wall at most 334 s × 1.10 cold and 3.6 s warm. | Completes with exit code 3. The output contains all 7,998 labels of `deps(U)`. The errors include the one of the distroless package. Cold wall at most 334 s × 1.10. |
| `deps(U)` with implicit dependencies | The same error. Exit code 7. | Completes with exit code 3. The output contains all 7,998 labels of `deps(U)` without implicit dependencies. The errors include the one of `@@bazel_tools+//src/tools/launcher`. |
| `deps(//cmd/...) except deps(//pkg/...)` (warm 4.3 to 5.6 s) | The same error. Exit code 7. | Completes with exit code 3 and the warning. |
| `deps(//...)` with the flag, on the tree with the fixes of the measuring session applied, against Bazel 9.3.3 `query --keep_going 'deps(//...)'` on the same tree (measured there: exit code 3, 9,295 targets, one error reported four times, once per label) | | Exit code 3. The labels equal Bazel's 9,295 after the names of repositories are brought to one form; every label in one output and not in the other is listed with its cause, and the gate fails on any that has none. The only errors are the unresolved labels into `go_sys`, one per label, four in all. The value is stored, and a repeat resolves one tag. |
| Each of the three, repeated with the flag on a warm tree | | Wall at most that of `deps(U)` as a new query in the same session × 1.5 + 1 (6.5 s today; about 3.5 s expected after the tables). Tag writes at most 50. No tag is written for a tainted key (counter). A query whose errors are all derived from values is stored, and its repeat is one resolve. |

A failed threshold blocks the step. It is not a reason to change the threshold.

### 6.1 Step K5: what can be measured, and how

**What is counted.** The builder counts, per query action: whether it ended failed or partial; the seconds of builder CPU it used; and whether the same requested key with the same set of failed keys was seen in the last 24 hours. The last needs a small table in the builder's memory. It is soft state for this measurement only: nothing is stored, and no result depends on it. Metrics: `bonanza_query_failing_evaluations_total{mode, repeated}` and `bonanza_query_failing_evaluation_cpu_seconds_total{mode, repeated}`, next to the same two for all query actions. The counters are cheap and stay on.

**After step K4, this measures what K4 does not cover.** A failing package whose error is raised by its `BUILD` file is then stored, and its repeats cost one resolve. What still repeats at full cost is a failure that comes from a dependency: a `.bzl` file that does not compile, a repository rule that fails, a fetch.

**There are no users yet whose queries could be counted for two weeks.** The earlier text asked for that; it cannot be done now. What exists:

| source | what it gives | what it cannot give |
|---|---|---|
| The demo cluster, driven by scripts | The cost of one repeat, for each kind of failure, measured: today 1.6 to 5.6 s for the failing queries on bb-storage, 0.3 s for a success. | How often anyone repeats. |
| A replay that stands in for CI | The share of query CPU that goes to failing queries when a fixed list of queries runs on every commit. The script runs the seven queries of `docs/query-measurements.md` on each of the 50 commits of bb-storage before `e96be66`, without and with `--keep_going`. | Whether a real CI would run such queries. No CI in this repository runs queries today (E: not checked beyond the workflow generator). |
| Developers' own use of the demo cluster | Real counters, from few people and few queries. | A rate that is stable enough to act on. |

**So the rule of KD19 is applied in two stages.**

1. *Now, modelled.* From measured costs and two stated assumptions. Let f be the share of query actions that fail for a reason K4 does not cover, c_f the cost of one such repeat, and c_s the cost of a query action that does not fail. The share of query CPU in repeats is f × c_f / (f × c_f + (1 − f) × c_s).
   - *Interactive model:* the same query again on an unchanged tree. c_s = 0.3 s (one resolve), c_f = 1.6 to 5.6 s today. The 10% line is crossed at f of about 0.6% to 2%. A user who repeats a failing query a few times before changing something is enough.
   - *CI model:* each query once per commit, so the tree changes between runs. A query that does not fail then costs what a query after an edit costs (5 to 8 s today, about 2 to 3 s expected after the tables), which is about what a failing one costs. The 10% line is crossed at f of about 10%: when one query in ten fails.
   - *The 60 s line* is a property of the failing key, not of a rate. A repository rule that runs for a minute on a worker and then fails crosses it on its first repeat. The replay includes one such rule, injected, to record the number. Whether real workspaces have them is what the counters will show.
   - The replay replaces the assumptions for the CI model with numbers for bb-storage. The interactive model stays an assumption.
2. *Later, counted.* When the counters of a cluster show at least 1,000 query actions from at least three clients, the rule is applied to them, and the modelled result is dropped.

The modelled result is reported as modelled, with the assumption that carried it. What it may start (KD20): a crossing of the line in the CI model may start the design of stored failures. Building them waits for the counted numbers of stage 2, or for the result of the replay. A crossing in the interactive model alone starts nothing.

### 6.2 Gate of step K4

Same machine, cluster, tree, scripts and rules as the gate of K3. Candidate against the tree after K3.

| metric | threshold |
|---|---|
| Queries that do not fail, without the flag and with it: keys, resolves, tag writes; cold, repeat, after the edit, as a new query | within 0.5% of the control; the repeat at 1 resolve; no `PackageLoadError` key is created |
| The same: stored tag keys and the references they point to | identical to the control |
| The same: wall and CPU of each process; the build gate | at most control × 1.05 + 1 (cold × 1.10); the build gate holds, and no build creates a `PackageLoadError` key |
| Each of the three failing queries of K3, with the flag, repeated on a warm tree | 1 resolve, at most 0.5 s, 0 keys computed |
| The same, first run with the flag | exit code 3; one `PackageLoadError` computed per failing package and none for any other; wall at most K3's × 1.10 |
| Repair: the failing `BUILD` file is corrected (test workspace), and the query run again | the stored partial result is not used; the output equals that of a run on empty storage; exit code 0. Then the error is put back: the partial result returns, and it is the stored one (1 resolve) if the file is byte-identical to before |
| A package that fails because a `.bzl` file it loads does not compile | `PackageLoadError` fails or holds no error; the query is partial and tainted; no tag is written for the tainted keys (as K3) |
| Against Bazel 9.3.3 with `--keep_going`, on a test workspace with a package whose `BUILD` file defines two targets, raises an error, and would define two more; for `//p:all`, `deps(//x)` where x depends on a target before the error and on one after it, and `rdeps(//..., y)` | the same labels in the output; exit code 3 in both; an error naming the package in both |
| The same test workspace, without the flag | the query fails, exit code 7 |
| Single builder against `force` | the same value, errors included, and the same stored tags |

## 7. Questions and answers

All questions of the first version are answered by the user.

| # | question | answer | recorded as |
|---|---|---|---|
| 1 | Exit codes | 3 and 7 for query, as in Bazel. Failures of the machinery keep 1. Other commands unchanged. | KD8 |
| 2 | A package that fails part of the way | Leaving the whole package out is accepted for now. `Package` is not changed for this. Bazel's behaviour was checked in its source (§3.1): it keeps the targets defined before the error. The difference is a known limitation with a possible later fix (§4.10). | KD12 |
| 3 | Storing failures | Not now. First measure how often failing queries are repeated. The rule for acting on the numbers is confirmed: more than 10% of query CPU in repeats, or a repeated failing query over 60 s. | KD10, KD19, step K5 |
| 10 | What a modelled result may start | A modelled crossing of the CI line may start the design of stored failures. Building waits for counted numbers or the replay result. | KD20, §6.1 |
| 11 | Only a failed request taints (KD21) | Accepted. An error a function derives from values it read is stored with the value. A run without the flag that finds the value prints the errors and no results, and exits with 7. | KD21, T14 |
| 9 | Stored partial results through `PackageLoadError` | Build it, right after the gate of `--keep_going`, with its own gate. | KD18, step K4, §6.2 |
| 4 | Early output without `--keep_going` | None. A failed query prints no results. | KD9 |
| 5 | Which errors to tolerate | Every error not on the list of machinery codes. | KD11 |
| 6 | Order | After the tables. | KD14 |
| 7 | Cap on reported failures | 100, plus the total count. | KD13 |
| 8 | `--keep_going` for builds | Yes, on the same two calls, after the query version is gated. Not started now. | KD15 |

No question is open.

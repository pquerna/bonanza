# sstriker/wip: all unmerged work in progress

This branch combines all of our unmerged work on Bonanza: open pull
requests, fixes that have no pull request yet, prototypes and design
documents. Use it to check whether something has already been addressed,
and to read or build the combined state.

- **Generated.** It is rebuilt from scratch with `tools/rebuild-wip.sh`
  on the `sstriker/wip-tools` branch, and force-pushed whenever a
  component changes. **Never base work on it, and never use it as a
  pull request base.** Use the source branch or PR listed below.
- **Base:** upstream `main` (github.com/bonanzabuild/bonanza) at
  `cb58a7900ab17fe74c11a53f3e43955efec72c0f`.
- **Generated on:** 2026-12-13.
- Each component is one merge commit, "Merge <component> (<source> @
  <sha>) into wip", with the component's head as second parent. So
  `git log --first-parent` lists them in order, and
  `git merge-base --is-ancestor <sha> origin/sstriker/wip` tells whether
  a commit is included.

## Components

| # | Area | What it addresses | Source | Head merged | Status |
|---|------|-------------------|--------|-------------|--------|
| 1 | Builder / metrics | Object pool metrics by object kind; objects written through typed MessageObjectWriters | [#78](https://github.com/bonanzabuild/bonanza/pull/78) (fork `sstriker/object-kind-metrics`) | `728d0ae8` | open PR |
| 2 | Storage | Batched object uploads: bidirectional `UploadObjects()` stream, bounded unsent results, up/downloader metrics, single-replica frontend option, storage write-path load generator | [#77](https://github.com/bonanzabuild/bonanza/pull/77) (fork `sstriker/storage-batching`) | `ac7386b0` | open PR |
| 3 | Client / analysis | `bazel test` support (TestResult, `run_tests`) | [#53](https://github.com/bonanzabuild/bonanza/pull/53) (fork `claude/test-command`) | `bf7f3c3e` | open PR |
| 4 | Starlark | `config_feature_flag()` | [#59](https://github.com/bonanzabuild/bonanza/pull/59) (fork `claude/config-feature-flag`) | `d1fcd379` | open PR |
| 5 | Dependencies | Patch bazel_lib's `write_source_file()` to resolve `out_file` correctly | [#86](https://github.com/bonanzabuild/bonanza/pull/86) (fork `claude/bazel-lib-to-label`) | `752cdafe` | open PR |
| 6 | Repositories | Named repo platforms, `--repo_platform_env`, `--repo_strategy`; per-variable `repository_os.environ`/`getenv()` dependencies | [#87](https://github.com/bonanzabuild/bonanza/pull/87) (upstream `sstriker/20261210-host-dependencies`) | `4566d146` | open PR |
| 7 | Credentials | `bonanza_credential_service`; fetchers obtain credentials on behalf of a build; results obtained with credentials only reused by builds that may obtain them | [#89](https://github.com/bonanzabuild/bonanza/pull/89) (upstream `sstriker/20261210-credentials-prototype`) | `98152916` | open PR (stack 1/3) |
| 8 | Credentials | `--credential_helper` for remote services; `--credential_host`; authenticated clients and fetchers | [#91](https://github.com/bonanzabuild/bonanza/pull/91) (upstream `sstriker/20261210-credential-identity`) | `84caf704` | open PR (stack 2/3) |
| 9 | Credentials | `bonanza_credential_helper`; workers serve credentials to commands of builds that carry a grant | [#93](https://github.com/bonanzabuild/bonanza/pull/93) (upstream `sstriker/20261210-credential-endpoint`) | `056ab1af` | open PR (stack 3/3) |
| 10 | Query | `attr()`/`labels()` can inspect the visibility of targets | [#99](https://github.com/bonanzabuild/bonanza/pull/99) (fork `sstriker/20261213-query-attr-visibility`) | `08bc762d` | open PR |
| 11 | Analysis | `target_compatible_with` on `alias()` is accepted and enforced | [#100](https://github.com/bonanzabuild/bonanza/pull/100) (fork `sstriker/20261213-alias-target-compatible-with`) | `4e19cf0f` | open PR |
| 12 | Starlark | `package()` permitted after targets have been declared | [#102](https://github.com/bonanzabuild/bonanza/pull/102) (fork `sstriker/20261213-package-after-rule`) | `343115fc` | open PR |
| 13 | Repositories | Reproducible `git_repository` fetch: single `git clone --revision` | `sstriker/20261212-git-repository-repro` | `cb02a953` | no PR yet: needs Git ≥ 2.49 on workers |
| 14 | Storage | Lease validation race at frontend startup: announce new incarnations hashes before use; don't invalidate leases for incarnations hashes of outdated views (includes `sstriker/20261213-incarnations-hash-alternation` `abc09709`) | `sstriker/20261213-lease-startup-race` | `6ac21ee2` | no PR yet |
| 15 | Analysis | RawActionResult values only store the outcome of an action (no worker ID, timings, resource usage), so re-running an action doesn't invalidate dependents | `sstriker/20261212-deterministic-action-results` | `48ed9ff3` | no PR yet (superseded in content by the version in #28 below) |
| 16 | Storage | Storage frontends answer lookups of absent tags from Bloom filters of shard keys | upstream `sstriker/tag-bloom-filter` (tip commit only) | `3b40a820` | no PR, kept PR-less on purpose |
| 17 | Performance | perf-base (merges of #77, #78, #86, #87, Ed's #92 and #95, plus demo tweaks), prototypes F1 (graphlet hit index), C3 (tag signature verification inside storage), C4 (streams for tag operations), F3 (builder-local tag resolution cache), action cache, frontier, fan-out, deep-cut cache fix | `sstriker/20261211_perf_int` | `32bd73e7` | prototype; depends on closed #92 |
| 18 | Docs | Cryptography overview: what storage and the scheduler can observe | `sstriker/20261213-cryptography-overview-exposure` | `fe650795` | design doc |
| 19 | Docs | Query design (fanned-out, streamed query evaluation) and `--keep_going` for query | `sstriker/20261212-query-design` | `c75cdbd0` | design doc |
| 20 | Docs | Cost of `bazel query` on bb-storage (measurement document only) | `sstriker/20261212-query-measurements` (doc commit only) | `ace49725` | design doc |
| 21 | Docs | Review of the fan-out follow-up design | `sstriker/20261212-fanout-design-review` | `d49bf0a4` | design doc |
| 22 | Docs | What the read-path changes expose to storage | `sstriker/20261212-storage-exposure-review` | `d55f1518` | design doc |
| 23 | Docs | Why two builds of bb-storage store different results | `sstriker/20261212-reproducibility` | `876acbc4` | design doc |
| 24 | Performance | F1 follow-up: pin what the graphlet hit index exposes to storage | `sstriker/20261211-proto-f1` | `46ec9059` | prototype |
| 25 | Performance / security | C3 follow-up: shards always verify tag signatures before storing; `NewResolver` always verifies | `sstriker/20261211-proto-c3` | `c96c955e` | prototype |
| 26 | Performance | C4 follow-up: round timeouts of tag stream operations up to whole seconds | `sstriker/20261211-proto-c4` | `89fa57df` | prototype |
| 27 | Performance | F3 follow-up: test that `GetStorageState` is subject to the frontend's authentication | `sstriker/20261211-proto-f3` | `072ee13a` | prototype |
| 28 | Performance | Action cache follow-ups: best-effort use, only successful commands cached, outcome-only results, more tests (supersedes `proto-actioncache` `089cb613`, which it contains) | `sstriker/20261211-actioncache` | `39b4fb33` | prototype |
| 29 | Demo | Restore the demo's second storage replica (undo perf_int's benchmark-only `fbe98218`) | commit on wip | — | wip only |

Order: components are merged in the order of this table. The design
documents (18–23) are merged after perf_int, rather than before it: each
of them is stacked on perf-base/fan-out code that perf_int contains in a
newer form, so merged after it they only bring their documents.

### Demo configuration

- perf_int's `fbe98218` "Run the demo deployment with a single storage
  replica" is benchmark-only. Commit 29 restores the two replicas (only
  `deployments/demo` configuration; no code changes).
- perf_int's other demo tweaks are kept:
  `4d51f158` "Register the demo worker as execution platform for
  self-hosting" and `6999f7bf` "Declare the demo worker's constraints
  instead of parenting @platforms//host". The demo also runs several
  builders (`c4f292d5`, fan-out) and can enable F3 with
  `BONANZA_PROTO_F3=1`.

## Conflict resolutions

Resolutions favour the newer version of a component. perf_int contains
older versions of #77, #78, #86 and #87; the PR heads merged before it
are newer. Generated files (`*.pb.go`) were never merged by hand: one
side was taken and everything was regenerated in the final "Regenerate
code after merging" commit.

Merge-time resolutions (recorded with `git rerere`, in `tools/rr-cache`
on `sstriker/wip-tools`):

- **#89 into #78** — `pkg/bazelclient/commands/build/do_build.go`: #89's
  two overrides (BuildSpecification and CredentialAuthorization), with
  #78's typed `*list_pb.ListBuilder[EvaluationsView]` callback and
  MessageObjectWriter encoding. `pkg/model/fetch/{BUILD.bazel,local_executor.go}`:
  union of #87's and #89's imports.
- **lease-startup-race into #77** — `pkg/storage/object/grpc/watermark_poller.go`:
  lease-startup-race's restructured poller (results published once per
  poll, incarnations-hash announcement), with #77's `d2a487c4` "Return
  the same lease validation context until it changes" re-applied on top:
  a per-shard cache of LeaseValidationContext messages, cleared when a
  poll's results are published. The test keeps lease-startup-race's
  expectations plus #77's `require.Same` check.
- **deterministic-action-results** — `raw_action_result.go`: kept #87's
  `convertDictToEnvironmentVariableList` next to the new
  `newOutcomeOnlyResult`, with the encoding adapted to #78's writers.
  (Superseded by actioncache below.)
- **tag-bloom-filter** — only the tip commit `3b40a820` is applied (a
  merge commit with the branch as second parent); its parents are a
  Dec 9 pre-version of #77. Adapted to #77: the frontend keeps #77's
  metrics-wrapped uploaders and replica names and wraps the tag
  resolver/updater with the key filter; the new config fields are
  renumbered after #77's; the demo only gains
  `tagKeyFilterRefreshInterval`/`tagKeyFilterSizeBytes`.
- **perf_int**:
  - MODULE.bazel and `patches/bazel_lib`: the newer #86
    (`write_source_file.diff`); perf_int's older `to_label.diff` is
    dropped.
  - Credentials (#89) vs the action cache: `ComputerFactory.NewComputer()`
    takes both `credentialGrant` and `actionCache`; the executor passes
    `action.CredentialGrant` into perf_int's `newRecursiveComputer()`;
    `http_file_contents.go` uses perf_int's action-cache/`runFetch()`
    structure, with #89's `CredentialGrant` set on the fetch Action.
  - `bonanza_builder.proto`: both; #89's field renumbered 25 → 27.
  - Bloom filter vs perf_int's tag prototypes: `tag.proto` has
    `GetKeyFilter`, `GetStorageState` and `ResolveTags`/`UpdateTags`;
    `NewResolverServer()` keeps the `getKeyFilter` argument (perf_int's
    streaming tests pass `nil`), frontends use
    `NewResolverServerWithStorageState()`; the frontend wraps perf_int's
    streaming resolver/updater with the key filter; the shard wraps
    perf_int's `NewTagRecordArrayFactory()` with the filtering factory.
  - `pkg/storage/tag/local/store_test.go`: upstream main's version (#95
    as merged).
  - `demo.sh`, `bonanza_builder.jsonnet`: union (credential helper and
    key; F3 switch, hoisting and tag cache settings).
- **proto-f1, proto-f3** — tests, test helpers and BUILD files: union with
  perf_int's newer tests.
- **proto-c3** — applied to perf_int's streaming code:
  `updaterServer.updateTag()` (shared by `UpdateTag` and `UpdateTags`)
  always verifies signatures; the shard uses the one-argument
  `NewTagRecordArrayFactory()` inside the bloom filter wrapper; the
  builder and frontend keep perf_int's streaming resolver.
- **actioncache vs deterministic-action-results** — actioncache contains
  `7fcc9558`, the same "Store only the outcome of an action in
  RawActionResult values" change rebased onto perf-base, which is newer
  than `48ed9ff3`. Its `raw_action_result.go` and test are used.
- **Generated code** — `*.pb.go` conflicts took one side and were
  regenerated in "Regenerate code after merging".

Semantic fixes that are not textual conflicts, amended into the merge
commit of the component named (`tools/fixups/<component>.patch`):

- **#53** — `test_result.go` called `MarshalAndEncodeDeterministic()`,
  which #78 unexports; it now uses `ActionEncoders.Writers`.
- **#100** — its new `visible_target_test.go` helper used the untyped
  `newObject()` callback; adapted to #78's typed one.
- **lease-startup-race** — it drops the `google/protobuf/empty.proto` and
  `emptypb` imports, which #77 still uses (`object.proto`,
  `uploader_server.go`, its test and BUILD file); restored. Its new
  announcement test passes #77's `maximumConcurrentUploadsPerStream`.
- **perf_int** — closes the bloom filter's `KeyFilter` message in
  `tag.proto`; removes `patches/bazel_lib/to_label.diff`; passes `nil`
  key filters in perf_int's streaming tests.
- **proto-c3** — perf_int's C4 `streaming_test.go` no longer passes the
  `verifySignatures` flag that C3 removes from `NewUpdaterServer()`.
- **actioncache** — its new `executor_action_cache_test.go` takes #89's
  `credentialGrant` in its ComputerFactory, and passes a `nil` fan-out
  client to `NewExecutor()`.

## Not included

- Merged PRs #97, #98, #101 and #103, and branches already on main.
- `sstriker/20261213-graph-generator` and `claude/refgraph-*`: a separate
  tool tree.
- `sstriker/proto-toolchain-resolution` and `claude/action-cache-proto`:
  superseded.
- The `-v2`, `-rebased` and `-review` copies of branches.
- `sstriker/20261211-proto-actioncache` (`089cb613`): contained in
  `sstriker/20261211-actioncache`, which is merged.
- From `sstriker/20261212-query-measurements`: `409a431b` "MEASUREMENT
  ONLY: count ComputeValue calls per key type; query scripts"
  (instrumentation, not meant to land) and `c6ca585c` (the same fix is
  on main as `27a504e1`).
- From `sstriker/tag-bloom-filter`: its five parent commits, a Dec 9
  pre-version of #77 (including a `BatchingUploader` and a
  single-replica demo), superseded by #77.

## Known caveats

- **Git ≥ 2.49** is required on workers by
  `sstriker/20261212-git-repository-repro` (`git clone --revision`).
- **Frontier and fan-out depend on Ed's #92**, which is CLOSED
  unmerged. It is his work, included through perf_int's perf-base
  (`fe4a2665`, #92 @ `c6639cec`), pending his new key-order version.
- **The prototypes have not been gated together in this exact
  combination** (perf_int plus the newer follow-ups plus the credential
  stack and the bloom filter). Results measured on perf_int don't
  necessarily carry over.
- C3's follow-up restricts the `verifySignatures` flag to
  `NewStorageShardResolver`; perf_int's `NewStreamingResolver` (C4),
  which frontends use here, still takes such a flag.
- Config field numbers that differ from the source branches, because
  two components added fields with the same number:
  `bonanza_builder.credential_authorization_pkix_public_keys` is 27
  (25 in #89), `bonanza_storage_frontend.tag_key_filter_refresh_interval`
  is 10 (11 on the bloom filter branch) and
  `bonanza_storage_shard.tag_key_filter_size_bytes` is 10 (9 there).
  Jsonnet configurations are unaffected.

## Verification

Run on the tree of this branch (before WIP.md), in a sandbox whose Bazel
setup overrides `com_github_buildbarn_bb_storage` and `aspect_bazel_lib`
with local checkouts:

- **Reformat tool:** run (through `tools/regenerate.sh`); its result is
  the "Regenerate code after merging" commit.
- **`bazel test //...`:** 54 of 66 test targets pass, and none fail.
  The other 12 don't build in this sandbox:
  `//cmd/bonanza_browser:bonanza_browser_test`,
  `//pkg/bazelclient/commands/build:build_test`,
  `//pkg/bazelclient/commands/test:test_test`,
  `//pkg/model/analysis:analysis_test`,
  `//pkg/model/command:command_test`,
  `//pkg/model/evaluation:evaluation_test`,
  `//pkg/model/fetch:fetch_test`,
  `//pkg/model/filesystem:filesystem_test`,
  `//pkg/model/filesystem/virtual:virtual_test`,
  `//pkg/model/render:render_test`,
  `//pkg/model/starlark:starlark_test`,
  `//pkg/storage/object/local:local_test`.
  They all depend on `//pkg/model/filesystem`,
  `//pkg/storage/object/local` or bb-remote-execution's `pkg/cas`,
  which fail to compile against the sandbox's bb-storage override
  (`Trace.ToForwardPath`, `lossymap.NewHashMapFromConfiguration`,
  `BlobAccess.Prefetch`). **Plain upstream main fails the same way in
  that sandbox.** This is caused by the sandbox, not by any component.
- **`go build` and `go test`** with the Go toolchain and go.mod's real
  dependency versions, with Bazel's generated sources (`computer.go`,
  `flags.go`, gomock mocks) overlaid: every package in `cmd/` and
  `pkg/` builds, and every test package passes, except
  `pkg/storage/object/local`: its mock of a function type can't be
  generated outside Bazel. No component changes that package.

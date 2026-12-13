# Storage metadata exposure of the read-path changes (2026-12-12)

Design review, no code. It audits what the read-path work exposes to storage, storage frontends and the scheduler beyond what they see today, and proposes mitigations that do not cost performance.

Audited trees:

| tree | head |
|---|---|
| integration, `sstriker/20261211_perf_int` | `7cc5752e` (merges F1, C3, F3, C4, action cache, frontier and fan-out stages 0-3) |
| `sstriker/20261211-frontier` | `74dda18` (not merged; deep entries without coverage references) |
| `sstriker/20261211-proto-fanout` | `7815fc5` (not merged; adds cut summaries and the remote batch runner) |
| `sstriker/20261211-f1`, `-actioncache`, `-c3` | as merged |

Base of every diff: `ac84ff12`. Performance figures are those of `docs/perf-int.md` and `docs/proto-fanout.md` (bb-storage on the demo cluster); none were measured for this review.

## 1. Summary

- **No change exposes content, keys or values to storage.** Everything new is either inside an encrypted payload or is an outgoing reference to an encrypted object.
- **No plain hash of guessable data reaches storage.** Tag key hashes are already keyed: the hashed message contains the encoders, and with them the encryption key (§2.2). Adding HMAC would change nothing that storage can see, so it is not recommended anywhere.
- **What is new is graph shape at rest.** Outgoing references now link objects that were separate tag roots before:
  - F1 links an initial entry to at most 8 graphlet entries of the same key;
  - deep entries link to the key's graphlet entry;
  - lease-coverage lists link a deep entry to the entries of every key between it and its cut. This is the largest item: it stores the dependency structure between frontier keys, which today can only be inferred by watching tag traffic.
- **Two mitigations are free and also save work:** drop per-unit whole-input entries and cut summaries (fan-out option A), and move cut lists into `Initial` (F6 §4.7).
- **Three exposures cannot be removed without a read-path cost** (§7). I recommend accepting and documenting them.
- C3 affects integrity only. F3 and C4 send no new metadata to storage beyond a per-operation timeout, which unary gRPC calls already carry.

## 2. Baseline

### 2.1 Observers

| observer | sees today |
|---|---|
| **S-rest**: a copy of the object and tag stores | every object's outgoing references, size (payloads are PADMÉ-padded, so to within about 12%), height and degree; equal plaintexts under the same key as equal references (encryption is deterministic); every tag's signature public key, key hash, reference and timestamp; leases |
| **S-online**: a storage shard or frontend operator | S-rest, plus every resolve, update, upload and download with its time and connection, the `grpc-timeout` of every call, hits and misses, lease renewals |
| **Sched**: the scheduler | platform key, client certificate, nonce, plaintext additional data (stable fingerprint, timeout), ciphertext and its size, timing, worker assignment. With the all-zero nonce used for deduplication, equal actions have equal ciphertexts |

Storage is trusted for availability, not for content. Builders, workers and holders of the seed are trusted.

### 2.2 Tag key hashes are keyed already

`pkg/model/tag/decodable_key_hash.go`: the tag key hash is the first half of the SHA-512 of the key message; the second half is the decoding parameters and is never stored.

- Evaluation tags hash `LookupTagKeyData`, which contains the reference of `ActionTagKeyData`, which contains `CommonKeyData.object_encoders`: the encoder configuration **including the encryption key** (`pkg/model/evaluation/executor.go:286-297`).
- Action cache tags hash `ActionResultTagKeyData`, which contains the same `CommonKeyData` and the action's encoders.

Consequences:

- Storage cannot compute the tag key hash of a guessed key, cannot test a guess against a stored hash, and cannot relate hashes of different keys.
- Sharing is already limited to holders of the same seed, signature key and parameters. A keyed hash would not narrow sharing further, and would not hide anything more. It is therefore neither needed nor harmful.
- This property is not written down or tested anywhere. It only holds while the encoders contain an encrypting encoder. See change U1.

### 2.3 What the baseline DAG shows

- A key's graphlet entry contains the evaluations nested into it and references their values. Hoisted dependencies are separate tags. **At rest, the entries of different keys are not linked**, apart from sharing value objects.
- Initial entries hold the lists of dependency keys in their payload. Outgoing references of those keys (e.g. an action reference inside a key) appear in the entry's header.
- S-online sees a builder resolve tags in dependency order, so it can estimate which tags belong to one build and, with effort, which depend on which. Concurrency of several hundred thousand resolves blurs this.
- The source tree is a Merkle tree. An edit writes a new spine of directory objects, so storage already sees which position in the tree changed, how deep it is, and the file's size.
- The number of tags written after an edit already shows how many keys were recomputed.

## 3. Findings

Severity is against §2: **none**; **minor** = already inferable from the DAG shape or, for S-online, from tag traffic; **real** = new information.

### 3.1 Table

| # | item | exposure beyond the baseline | severity | mitigation | cost |
|---|---|---|---|---|---|
| 1 | F1 graphlet-hit index | header of the initial entry references up to 8 graphlet entries: these tags belong to one key; variant count 1-8 | S-rest minor (new at rest, capped); S-online none | accept; keep cap a global constant; tests (F1-a, F1-b) | none. Moving the references into the payload costs one resolve per lookup, which undoes F1 (§7) |
| 2 | Frontier: deep entry → graphlet entry | every deep entry of a key references the key's graphlet entry. In-degree of that object = number of cut states that gave the same result, not capped | minor | accept; document | none. Payload-only costs one resolve per deep hit (§7) |
| 3 | Frontier: cut lists (`DEEP_CUT`) | one more tag and object per key and stop set. Size ≈ number of cut keys; rewritten when the cut changes; shared B-tree nodes between keys with the same cut; 29k `NotFound` resolves in a cold build give the number of frontier keys | minor (same class as the dependency lists in `Initial`) | move cut lists into `Initial` (FR-1) | negative: one resolve less per deep lookup, no `NotFound` resolves on cold builds |
| 4 | Frontier: tag keys (`stop_set_hash`, `never_nested_key_types_hash`, hash of cut values) | none: all inside the keyed tag key hash | none | none | - |
| 5 | Fan-out: lease-coverage lists | header of a deep entry references the entries of all keys between it and its cut, its own finer entries and their cut lists. Stores the dependency structure between frontier keys, per-key subgraph sizes, and one root per build that reaches every entry | **S-rest real**; S-online minor | cover frontier entries only (FO-2); bound nesting (FO-3). The rest is inherent to leases | FO-2 and FO-3 negative or neutral. Removing it entirely is not possible without re-resolving skipped tags (§7) |
| 6 | Fan-out: whole-input entries per unit | one tag per unit per input state: 43,504 cold, 18,258 per edit. Shows how many units an edit **visits**, including unchanged ones; with item 5, one linked generation of entries per edit | **real** (count); minor otherwise | drop them (FO-1, option A of `proto-fanout.md` §8.3) | negative: −18,258 resolves and writes per edit, −26% cold builder CPU with the summaries |
| 7 | Fan-out: cut summaries | payload only. Entry size grows with the unit's cuts for every coarser stop set | minor | removed by FO-1 | negative |
| 8 | Fan-out: task Actions and Results in storage | one Action object per task run, all referencing the build's overrides object; sizes ≈ batch size and number of needed keys | minor | accept | - |
| 9 | Fan-out: tasks through the scheduler | Sched sees every task: builder certificate → builder platform, count (8,150 runs for bb-storage), timing, and equal ciphertexts when a task is re-run | **real for Sched**, low value | keep `stable_fingerprint` unset (FO-5); optional random nonce (FO-6) | FO-5 none. FO-6 loses in-flight deduplication: configuration, off by default |
| 10 | Fan-out: route hash | `GetRouteHash` = first 8 bytes of the SHA-256 of the **plaintext** key. Today only in memory and in the encrypted `Result`. If route affinity later sends it to the scheduler, a guessed key can be confirmed, and it is equal across clients and seeds | none today; **real if exposed** | never send it in plaintext; send a bucket index or a keyed value (FO-4) | none |
| 11 | Action cache | one tag per action → entry object with one reference to the result. No link from the entry to the action object. Equal actions map to the same tag only for the same signature key, seed and platform | none to minor | none needed; tests (AC-a, AC-b) | - |
| 12 | C3 checksum and verification location | none. Integrity: with `boundary`, a party that can write to a shard's disk can make the shard and frontend serve a forged record; clients still reject it | none (exposure); integrity unchanged end to end | keep client verification unconditional; do not ship `client-only` (C3-1, C3-2) | none |
| 13 | F3 builder tag cache, `GetStorageState` | nothing new to storage. Fewer, later, batched resolves. `GetStorageState` returns watermarks and a layout hash **to clients** | none | same authorization as `ResolveTag` (F3-1) | none |
| 14 | C4 tag streams | per-operation `timeout` = time until the caller's deadline; operation IDs count per stream | none (unary calls carry `grpc-timeout`) | round the timeout up (C4-1) | none |
| 15 | Builder-local debug output | `BONANZA_PROTO_FANOUT_DUMP_DIR` writes key, value fingerprint and entry reference per key in plaintext; metrics carry key type and stop-set names | none for storage | keep the dump off by default and out of any deployment (FO-7) | none |

### 3.2 F1: index of graphlet hits

- `LookupResult.Initial.graphlet_hits`: `tag_key_hash` is in the encrypted payload; `lookup_result_reference` is an outgoing reference, so it is in the plaintext header.
- **What storage learns.** The objects under up to 8 subsequent tags belong to the same key as this initial tag, and the key has had at least that many variants. A variant is one combination of dependency values: a configuration, or a state of the sources.
  - S-online could already pair an initial resolve with the subsequent resolve that follows it.
  - S-rest could not. The count is capped at 8 and the set keeps the largest hashes, so it does not show recency.
- **What it does not learn.** Which key, which dependencies, or the tag key hashes themselves. The dependencies hash is not stored, so the decoding parameters of a graphlet entry cannot be derived from the index, as the F1 review required. A holder of the evaluation-cache key still needs the initial tag's key data to read the index.
- The initial entry is rewritten under the same tag key more often than before. It is encrypted in keyed mode with AES-GCM-SIV, which only reveals equality of plaintexts when a nonce repeats. No issue.
- **Mitigations considered.**
  - *References in the payload.* The initial tag's lease would no longer cover the graphlet entries. A reader would have to confirm completeness of each one, which is the resolve that F1 removes (39.9k → 24.0k resolves per edit). Rejected.
  - *Pad the count to 8.* Outgoing references must be unique and must exist, so dummies are not possible. Rejected.
  - *A per-builder switch or size.* It would make stored entries depend on configuration, which the design principles forbid. The cap stays a global constant.
- **Verdict:** accept. Keep the comment in `cache.pr` that already states the exposure.

### 3.3 Frontier: deep entries and cut lists

Tag key of a deep entry: evaluation key, scope `DEEP`, `stop_set_hash`, hash of the cut keys' `DependenciesHashRecord` references. All of it is hashed together with the encoders (§2.2). `stop_set_hash` and `never_nested_key_types_hash` are plain SHA-256 of key type names, but they only exist inside that keyed hash. Storage cannot tell which stop set a tag belongs to, or that two tags share one.

**Cut lists.** `LookupResult.deep_cut_keys` is a `List<Keys>`: a B-tree of the keys' `Any` messages, sorted by key reference, in the payload. It is written by `storeLookupResult` under the `DEEP_CUT` tag, so the top object is encrypted in keyed mode and B-tree children deterministically.

| storage learns | how | baseline equivalent |
|---|---|---|
| roughly how many keys are in the cut, e.g. how many source files a target depends on | object size, B-tree height and degree | size of the dependency lists in `Initial` |
| that the dependency set of a key changed, as opposed to only a value | the `DEEP_CUT` tag is rewritten; a deep entry alone is a new tag | `Initial` is rewritten |
| that two keys have the same or overlapping cut | shared child nodes of large lists | same for `Initial` |
| objects referenced by cut keys | outgoing references of the key messages | same for `Initial` |
| number of frontier keys in a cold build | 28,838 `NotFound` resolves, one per key and stop set | none |
| which keys a key depends on | **not learned**: keys are in the payload | - |
| tier structure | **not learned on the frontier branch**: tags of one key are not linked to each other. With coverage lists (§3.4) a coarser entry references the finer entries of the same key, which shows the number of stop sets | - |

**Deep entry → graphlet entry.** `HitDeep.graphlet_lookup_result_reference` is an outgoing reference. Every deep entry of a key, for every stop set and every cut state, points at the key's graphlet entry. Storage can count them: how many input states left this key's result unchanged. Unlike F1 this is not capped. Putting the reference in the payload means a second resolve per deep hit to obtain a lease (about 3.7k per edit on bb-storage, and the no-op build goes from 1 resolve to 2). Rejected.

**Mitigation FR-1: cut lists in `Initial`.** This is F6 §4.7 and item 3 of "what is missing" in `perf-int.md`. It removes the `DEEP_CUT` tag, its object, its rewrite signal and the `NotFound` resolves; cut-list changes then look like the `Initial` rewrites that exist today. It saves one resolve per deep lookup. The cut list stays advice: it can cause a miss, never a wrong hit. It is a function of the key type's stop sets, which are global, so the design principles hold.

### 3.4 Fan-out

**Lease-coverage lists** (`HitDeep.covered_lookup_results`, merged in the integration tree). A sorted, deduplicated B-tree of `DecodableReference`s. The references are outgoing references; the decoding parameters are in the payload. For a deep entry of K they are, for each key strictly between K and its cut, its initial entry, missing-dependency entries and graphlet entry, or its deep entry and cut list if that entry's stop set contains this one; plus K's own lookup chain and finer entries.

- **What S-rest learns.**
  - Which entries lie below which frontier key: the dependency structure between frontier keys, at the granularity of tiers. Before, entries of different keys were unlinked at rest.
  - Per key and stop set, how many keys lie between it and its cut (the list length; the metric `frontier_deep_entry_covered_lookup_results` shows the same numbers to the builder's operator).
  - A root per build: the requested key's coarsest entry reaches every entry of the build. Comparing two roots gives the set of entries an edit replaced and the chain of frontier keys above the edited file.
  - With the source tree's own Merkle spine (§2.3), an attacker can go from "this file position changed" to "these many targets, at these tiers, depend on it". That is the main new inference.
- **What it does not learn.** Keys, values, key types, or which stop set an entry is for.
- **What S-online gains.** Little: resolve order already suggested the same structure. The frontier in fact removes most of that traffic (371k → 40k resolves per edit, 1 for a no-op), so S-online sees **less** per build than today, while S-rest sees more.
- **Why it cannot simply be removed.** Storage keeps alive what a tag references. A deep hit skips the lookups that used to renew the skipped entries. Either storage is told what to keep (references in the header), or the builder renews by resolving, which is the work the frontier removed. See §7.
- **What can be reduced for free.**
  - FO-2: cover only the entries of frontier keys, with cut lists in `Initial` (F6 §4.7). Fewer references per entry, and less of the structure between frontier keys is stored. `proto-fanout.md` §8.2 attributes 15% of cold builder CPU to building these lists, so this saves work. It needs the argument that non-frontier entries between frontier keys stay alive through the graphlets that nest them; that is the same open question as in `proto-fanout.md` §6 question 2, and it must be settled there.
  - FO-3: option C of `proto-fanout.md` §8.3 (bound nesting by height). Needed for the 255 height limit anyway. It changes the shape of what is exposed, not the amount; it is listed because it must not become scheduling-dependent. Height derives from content, so it is acceptable.
  - Sorting stays by reference, as built. F6 §4.4 suggests sorting by key so that consecutive states share chunks; inside the payload either order is invisible, and header references are always sorted by their bytes.

**Whole-input entries per unit.** Tag key: the unit's key, scope `DEEP`, the empty stop set, the hash of all overridden values. Any edit changes all of them.

- Storage sees one new tag per **visited** unit per input state: 43,504 on a cold build of bb-storage, 18,258 per edit. Today the number of new tags after an edit shows how many keys were recomputed; this adds how many units were merely visited.
- Through coverage, the whole-input entries of one input state reference each other. Storage holds one linked generation per edit, for as long as leases last.
- FO-1 (drop them, keep the requested key's whole-build entry) removes this. It is already the recommendation of `proto-fanout.md` §8.3 on cost grounds; this review adds a second reason. If the design review keeps them, the exposure stays and is rated real for the count.

**Cut summaries** (`HitDeep.cut_summaries`, unmerged). Stop-set hash, keys, and the concatenated `DependenciesHashRecord` references, all in the payload. A `DependenciesHashRecord` reference is a plain hash of a key reference and a value, so it must stay in a payload; it does. Storage only sees larger whole-input entries. FO-1 removes summaries altogether.

**Evaluation Actions sent to other builders** (unmerged, `fanout_remote.go`).

- *Storage.* Each task run uploads an `Action` object: the batch's keys, `fan_out`, and a reference to the coordinator's overrides object. All tasks of a build, and the client's own action, reference the same overrides object, so storage can count the task runs of a build and estimate batch sizes from object sizes. `Result.needed_keys` is in the encrypted result object. Minor: the number of tags written already indicates build size.
- *Scheduler.* It now sees analysis as many actions from a builder's client certificate to the builder platform, instead of one action per build: count, timing, concurrency, and, because the nonce is all zeros, that a task was submitted again after its needed units finished. That shows the size and rough depth of the analysis graph. Before, the scheduler only saw the build's commands and fetches. The scheduler cannot read keys.
  - FO-5: tasks set no `stable_fingerprint` today. Keep it that way, or derive it from the key type only. A fingerprint derived from keys would be a plain hash in the scheduler's hands.
  - FO-6: a random nonce per task run hides re-runs, but gives up deduplication of identical in-flight tasks, which is useful when two coordinators build the same thing. Offer as builder configuration, off by default. It shapes no stored entry. `ActionSetCiphertext` (`pkg/encryptedaction/action.go:49-51`) always uses the all-zero nonce today and has a TODO for a random one, so this builds on an upstream change.
  - Hiding the count would need dummy tasks or fixed-size batches. Both cost work. Not recommended.
- *Route hash.* `GetRouteHash(keyReference)` is the first 8 bytes of the key reference, a SHA-256 of the plaintext key message. Keys are guessable (a target label and a configuration). Today the value stays in builder memory and in the encrypted `Result`, so nothing is exposed. Route affinity (design §6.2, not built) needs the scheduler to route on something. FO-4: whatever is sent in plaintext must be either the bucket index (hash modulo the number of builders), or a value keyed with a secret derived from the action's encoders. Both cost nothing. A keyed value limits affinity to builders that hold the same seed, which is exactly the set that shares cache entries, so nothing is lost.

### 3.5 Action cache

Tag key (`ActionResultTagKeyData`): signature public key, reference format, entry encoders, platform public key, action encoders, action reference with its decoding parameters, action type, timeout. Hashed as in §2.2.

- **Can storage correlate identical actions across builds?** Yes, as today. The same action from the same builder resolves the same tag. In the baseline the `RawActionResult` evaluation key embeds the action reference, and its initial tag is also equal across builds, since `ActionTagKeyData` holds the hash of the overridden key **references**, not their values.
- **Across clients?** Only when they share the seed and the builder's signature key, which is the intended sharing. A different seed gives different encoders, a different action object and a different tag. No correlation across seeds.
- **What is new.**
  - One more tag per cached action, pointing at a small entry object with exactly one outgoing reference, the result. Storage can recognise that shape and count cached actions. The scheduler already sees every action.
  - The tag survives a change of evaluation parameters (hoisting limit, chunking, frontier set). Storage can link builds before and after such a change through the action tags. It could already do so through unchanged source and output objects.
  - The gap between the missed resolve and the update approximates the action's duration. The baseline shows the same gap on the `RawActionResult` tag.
- **A property worth keeping.** The entry does not reference the action object, so the cache adds no link between an action's inputs and its result. And the tag key contains the entry encoders, which are the evaluation action's encoders: a worker, which holds the action's key and reference, cannot compute the tag key hash and so cannot look up or recognise results of other actions.
- **Verdict:** none to minor, nothing to change. Two tests pin the properties (AC-a, AC-b).

### 3.6 C3

- The checksum is FNV-1a over the record's own bytes, stored next to them on the shard's disk. It adds no information. The mask distinguishes records verified before writing from unverified ones; that is the shard's own configuration.
- It is unkeyed, so it detects corruption, not tampering. A keyed checksum would need its key on the same disk and would not stop a party that can write there. Not recommended.
- Integrity by mode:
  - `boundary`: signatures are verified when a tag enters a shard. A forged record on disk is served by the shard and passed on by the frontend, which also runs its lease check on the forged reference. The builder and scheduler still verify (`verifySignatures = true` in both), so a client never accepts it. The effect of tampering is a miss and wasted lease work, which a party with disk access can cause anyway.
  - `client-only`: any party that can reach a shard's `UpdateTag` can store values that clients reject, and displace valid ones. Measurement only.
- **Verdict:** integrity only, no exposure. C3-1: client-side verification must not become configurable. C3-2: remove `client-only` before this leaves the prototype, or reject it outside tests.

### 3.7 F3 and C4

- **F3.** The cache lives in the builder. Its keys are (namespace, signature public key, tag key hash); a tag key hash can only be computed with the seed, so one client cannot read another's cached tags by going through the builder. Storage sees fewer resolves on the critical path and a batch of re-resolves per refresh interval, in no dependency order: less timing information than today. `CacheControl` is passed through the context, not over the wire.
- **`GetStorageState`** flows from storage to the client: per replica, the watermark and the hash of the layout and incarnations. It tells a client when storage lost data or changed layout. F3-1: serve it under the same authorization as `ResolveTag`.
- **C4.** A stream operation carries an ID, namespace, key, minimum timestamp and `timeout`. The timeout is `time.Until(deadline)` of the caller's context. Operations of one build share an absolute deadline, so the frontend could group a stream's operations by build. Unary calls expose the same through `grpc-timeout`, so this is parity. C4-1: round the timeout up to a coarse step (e.g. the next power of two in seconds). It costs nothing and removes the grouping. IDs only count operations, which the frontend sees anyway.

## 4. Mitigations considered and not recommended

| mitigation | why not |
|---|---|
| HMAC or other keyed hashes in tag keys or indices | tag key hashes are keyed through the encoders (§2.2). No plain hash is visible to storage. No gain; it would be a second secret to manage |
| References in the encrypted payload (F1 index, deep entry → graphlet, coverage) | storage only keeps alive and checks completeness of what the header references. Each such reference then needs its own resolve or renewal: +1 resolve per F1 lookup, +1 per deep hit, and for coverage the 371k resolves per renewal period that the frontier removed |
| Padding or bucketing reference counts | outgoing references must be unique and present; dummy objects would have to be stored and leased. Payload sizes are already padded |
| Per-builder switches for F1, cut lists or coverage | stored entries must depend on content only and be global |
| Dummy tasks or fixed batch sizes towards the scheduler | measurable CPU and scheduling cost for a low-value signal |
| Keyed C3 checksum | the key would live with the data |

## 5. Recommended changes, in order

Ordered by exposure removed per unit of work. "Cost" is the effect on the figures of `perf-int.md`.

| # | branch | change | exposure removed | cost |
|---|---|---|---|---|
| FO-1 | fan-out | Drop per-unit whole-input entries and cut summaries; keep the requested key's whole-build entry; find delegated units through their tiered entries (`proto-fanout.md` §8.3 option A) | items 6 and 7; the whole-input links of item 5 | negative |
| FR-1 | frontier | Store cut lists in `LookupResult.Initial`, per stop set, instead of under a `DEEP_CUT` tag (F6 §4.7) | item 3: one tag and object per key and stop set, the rewrite signal, 29k cold `NotFound` resolves | negative |
| FO-2 | fan-out | Decide the coverage rule with exposure as a criterion: cover frontier entries only if the lease argument holds (F6 §4.7); otherwise keep the full lists and record the exposure in `cache.pr` | part of item 5 | negative or none |
| FO-3 | fan-out | Bound coverage nesting by object height (option C). The rule may depend on heights only | none; keeps item 5 content-defined | none |
| FO-4 | fan-out | Route hash: never in plaintext outside the builder. For route affinity, send the bucket index or a value keyed from the action's encoders | item 10 | none |
| FO-5 | fan-out | Tasks carry no `stable_fingerprint`, or one derived from the key type only | part of item 9 | none |
| C4-1 | c4 (`sstriker/20261211-c4`) | Round the per-operation timeout up to a coarse step | item 14 | none |
| C3-1 | c3 | Signature verification in clients of storage (builder, scheduler) is unconditional, not a parameter that configuration can reach | item 12 | none |
| C3-2 | c3 | Remove `client-only`, or refuse it outside tests | item 12 | none |
| F3-1 | f3 (`sstriker/20261211-f3`) | `GetStorageState` under the same authorization as `ResolveTag` | item 13 | none |
| F1-1 | f1 | No code change. Keep the exposure note in `cache.pr`; add tests F1-a and F1-b | - | none |
| AC-1 | actioncache | No code change. Add tests AC-a and AC-b; state in `executewithstorage.pr` that the entry must not reference the action | - | none |
| U1 | upstream baseline | `docs/cryptography_overview.md`: state what storage sees (§2.1), that tag key hashes are keyed through the encoders, and that this needs an encrypting encoder. Add test U-a | - | none |
| FO-6 | fan-out, on top of an upstream baseline change (random nonce in `ActionSetCiphertext`) | Optional builder setting: random nonce for task actions. Off by default | re-run linkage in item 9 | loses in-flight deduplication of tasks when enabled |
| FO-7 | fan-out | `BONANZA_PROTO_FANOUT_DUMP_DIR` stays a test aid: not in any deployment file, removed with the prototype switches | item 15 | none |

C4-1 and F3-1 are assigned to the C4 and F3 branches, which are outside the list of branches given for this review; they can equally be applied on the integration tree.

Design principles: FO-1, FR-1, FO-2 and FO-3 change what is stored, and each is a function of key types, stop sets and content only. FO-4 to FO-6, C4-1 and the C3 and F3 items change no stored entry and no tag key.

## 6. Tests and checks per mitigation

| id | test or check | demonstrates |
|---|---|---|
| FO-1 | `TestFanOutStoredTags`, `TestFanOutIdentity`: the stored tag sets contain no entry with the empty stop set other than the requested key's; `cut_summaries` no longer exists in `cache.pr`. Counter `frontier_deep_entries_written_total{stop_set="overrides"}` equals the number of requested keys on a cold build and on an edit | whole-input entries and summaries are gone, and stored tags are still identical with and without fan-out |
| FO-1 (perf) | the `perf-int.md` edit benchmark: resolves on the critical path back to the `nowholeinput` figures (edit 2: 582) | no regression |
| FR-1 | `TestRecursiveComputerCacheDeepEntries`: no tag with scope `DEEP_CUT` is resolved or written; a cold build resolves no tag that a build without the frontier would not, other than deep entries. Count `NotFound` resolves in the cold benchmark | cut lists moved; fewer resolves |
| FO-2 | the lease test of `proto-fanout.md` §1 (stage 2): after a no-op build and removal of every object not reachable from a resolved or updated tag, an edit recomputes only the changed keys. Run it with the reduced coverage rule, and keep the negative control (coverage off recomputes clean keys) as a committed test | the smaller lists still keep alive what a deep hit skips |
| FO-2 (shape) | new test on the in-memory object store: for every stored object, collect header references; assert that a deep entry's header contains only its graphlet entry, entries of frontier keys, and B-tree children | the header exposes no more than the rule says |
| FO-3 | harness of `recursive_computer_fanout_identity_test.go` with a deep chain: maximum object height stays below the threshold under `force` and single builder, and the stored tags are identical in both | height bounded, still content-defined |
| FO-4 | unit test: the scheduler-visible parts of a task action (`platform_pkix_public_key`, `client_certificate_chain`, `nonce`, `additional_data`) are equal for two batches that differ only in keys of the same bucket; `GetRouteHash` has no caller outside `pkg/model/evaluation` (grep check in review) | no key-derived value reaches the scheduler |
| FO-5 | same test: `additional_data.stable_fingerprint` is empty, or equal for two different keys of one type | no plain hash of a key in plaintext |
| FO-6 | unit test of the runner: with the setting, two runs of the same batch give different nonces and ciphertexts; without it, identical | re-runs unlinkable when enabled; default unchanged |
| C4-1 | `streaming_test.go`: operations issued under deadlines that differ by less than the step carry equal timeouts; the server still stops an operation after its timeout | grouping by deadline removed, behaviour kept |
| C3-1 | existing "streaming tag resolver with and without verification" test, plus a test that a value with an invalid signature returned by a fake frontend is rejected by the builder's resolver stack, including through F3's cache | end-to-end integrity does not depend on the storage mode |
| C3-2 | `ParsePrototypeVerificationMode("client-only")` returns the default (or the shard refuses to start) | mode not reachable in a deployment |
| F3-1 | `resolver_server_test.go`: a caller that is denied `ResolveTag` is denied `GetStorageState` | parity |
| F1-a | `graphlet_hit_index_internal_test.go`: encode an initial entry with a full index; assert that none of the indexed tag key hashes, and no dependencies hash, occurs in the encoded object's bytes, and that the header holds at most `maximumGraphletHitsCount` references beyond those of the dependency lists | the index leaks references only, and the cap holds |
| F1-b | same file: the index content is independent of insertion order (exists); add that it is independent of builder configuration | global, content-defined |
| AC-a | `action_cache_test.go`: the header of `ActionResultCacheEntry` holds exactly one reference, the result; the action reference is absent | no input-to-result link at rest |
| AC-b | `caching_client_test.go`: the tag key hash changes when only the entry encoders' key changes, and when only the action encoders' key changes | neither a worker nor storage can compute the tag key |
| U-a | `pkg/model/tag`: for `LookupTagKeyData` built by `getCacheLookupTagKeyHash`, changing only the encryption key of the encoders changes the tag key hash | tag key hashes are keyed |
| all | `bazel test //...` with `--distdir`, and `reformat` without a diff, on each branch | nothing else changed |

## 7. What cannot be mitigated without a performance cost

1. **F1's links and variant counts (item 1), and the deep entry → graphlet link (item 2).** Hiding them means references in the payload, which means a resolve to obtain a lease: about +16k resolves per edit for F1 (it would undo F1), +3.7k per edit and a second resolve on a no-op build for deep entries.
2. **Lease-coverage references (item 5).** Storage must be told what a deep hit keeps alive. The only alternative with today's lease semantics is renewing by resolving the skipped tags, in the background at best: the 371k resolves per renewal period that the frontier removed, or cache rot below deep hits (F6 §4.4 calls coverage "not an option"). FO-2 reduces the amount; the remainder is the price of the read-path gains. This is the one finding rated real that stays.
3. **The scheduler seeing the number and timing of fan-out tasks (item 9).** Hiding the count needs dummy or fixed-size tasks; hiding re-runs (FO-6) gives up in-flight deduplication.

If whole-input entries are kept by the design review (FO-1 not taken), item 6 joins this list: its count signal cannot be hidden while one tag is written per visited unit.

## 8. Limits of this review

- Read from source and the existing documents. Nothing was built or run; no byte-level dump of stored objects was inspected. Tests F1-a, AC-a and "FO-2 (shape)" are the checks that would confirm the header contents claimed here.
- "Storage cannot compute tag key hashes" assumes the encoders contain an encrypting encoder with a secret key. A deployment that only compresses has no confidentiality at all, with or without these changes.
- F6 §4.7's coverage rule (FO-2) is read from `f6-design.md`; its lease argument is not proven there or here.
- Traffic analysis by S-online is described qualitatively. No attempt was made to reconstruct a graph from a resolve trace.

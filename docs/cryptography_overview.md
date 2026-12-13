# Bonanza Cryptographic Design

Bonanza is designed to be useful even in situations where not all users trust all parts of the infrastructure. To do so it uses cryptography in several places that might not immediately feel obvious. This document is my (Lucas Meijer)'s attempt to describe how all of this works from a "you might not be a crypto expert" perspective.

## Storage Layer

The storage layer itself is oblivious of encryption - users can add encryption on top through a configurable stack of encoders. Before objects get written to storage, they go through these encoders. A typical setup would first compress, then encrypt. Only the payload of the objects get encrypted. The header that contains the 40-byte references that point to other objects are unencrypted. These references contain SHA256 content hashes of the encoded objects they point to. This allows the storage layer to do things like garbage collection, or quickly being able to answer questions like "is object X and everything it recursively points to still in storage".

The encryption key is stored in the binary encoders configuration message. bonanza_bazel uses a separate key for each kind of object (directories, chunks of files, lists of file contents, actions processed by workers, evaluation requests and results exchanged with the builder, analysis results and Starlark values). These keys are derived from the value of `--remote_encryption_seed` using HKDF-SHA256, so that only the seed needs to be provided. This means that a key for one kind of object can be handed out (e.g., to inspect the contents of files) without granting access to other kinds of objects. The initialization vector (IV) is stored in the parent object's encrypted payload for enhanced security. 

## Execution Layer

In the execution layer, things get more complicated:

### Routing Done by the Scheduler

When a worker node like bonanza_worker, or bonanza_fetch connects to the scheduler, it doesn't say "Hey! I can run Mac jobs, send them my way!". It advertises itself with a public key. When a client wants to send a job to this worker, it has to know that worker's public key. So a client needs to know "the public key all the Mac bonanza_workers in my cluster have been setup with", in order to get Mac jobs to actually execute. Notice that the Scheduler has no idea what kind of work the worker does. It does not know it's a Mac worker, it does not know it's bonanza_worker or bonanza_fetcher, or a custom worker type it has no idea even existed.

### Workers Only Accepting Jobs from Clients They Trust

We refer to "the thing that sends some action to the scheduler to get executed" as a client. bonanza_bazel sends action requests to bonanza_builder. bonanza_builder itself is a client when it sends actions to bonanza_worker's. Not all clients are allowed to send actions to workers of their choosing. The worker needs to be okay with that. 

The way this works is whoever configured the worker, configured it with a certificate authority's public key. This means "only accept jobs from clients that identify themselves with a certificate that was signed by this certificate authority. I'm providing you with the certificate authority's public key so you can verify if a client's certificate was signed by it or not".

### Client-Worker Communication Not Trusting the Scheduler

The client and the worker do not communicate directly. They talk through the scheduler. But they're designed to not have to trust the scheduler. So to prevent the scheduler from snooping on whatever work the client is asking the worker to do, they encrypt all of their communication. The bulk of the communication actually does not flow through the scheduler, but it flows through the storage layer. If bonanza_builder wants bonanza_worker to compile a C++ file, it will have put that C++ file in storage, put a directory contents message in storage that points to that C++ file. When the worker has compiled the C++ file into a .o file, the worker will have placed that .o file in storage for the client to read.

The communication that does flow through the scheduler is "hey, please execute the action I put into the storage at 0xdeadbeef for you" and the corresponding message on completion "hey, the work is done, you can find your results in storage at 0xbeefdada". It might feel like overkill to encrypt this communication, but it's not, because part of what's being communicated is not just the bonanza-reference that points into the storage, but also the decryption key to decrypt that data, as discussed in the [Storage Layer Encryption](#storage-layer-encryption) section.

This encryption uses [Elliptic-curve Diffie–Hellman](https://en.wikipedia.org/wiki/Elliptic-curve_Diffie%E2%80%93Hellman) where both the client and the worker are able to produce a shared secret by combining their own private key with the other's public key. To do so, only public keys have to be exchanged. This allows the two parties, and only these two parties, to generate the same shared secret. This shared secret is then used to encrypt/decrypt all communication that happens between a client and worker as part of requesting a job to be done, and reporting its results.

The shared secret actually gets massaged a little bit extra by XOR-ing the first bit with 1, 2 or 3, depending on the direction of the message. When this is required the .proto docs specify it explicitly. There's also a 12-byte random sequence called 'nonce' that gets thrown in the mix. The nonce and the bit flipping are done to make the crypto harder to crack.

### Client being protected against a rogue Worker.

A client wants to be sure that the worker that ends up doing the job the client asked for, is actually a worker that it trusts. Since
routing is done with a public key, a rogue worker could connect to the scheduler saying "hey, i'm a worker with this key too, send jobs my way!".
An adversarial worker like that would not be able to decrypt any of the client's request, nor would it be able to send back a result message. The worker doesn't have the private key required to generate the shared secret required to decrypt the clients request. This secret is also necessary to send a response back to the client that the client will be able to decrypt. There might still be a DDOS attack vector here, but no data leak one.

It's also worth noting that even though the client needs to ensure that the responses that it receives are actually created by a worker that it trusts, the scheduler also tries to help here. Any workers attempting to synchronize against the scheduler must also provide to the scheduler that they are in the possession of the platform's private key. This ensures that rogue workers can't hook into an arbitrary platform and steal work.


### Configuration Example

A program like bonanza_builder is both a worker (you can ask it to do a build for you), but also a client (it can ask a bonanza_worker to execute a job). It uses different keys for these roles. Because it is a worker it's configured with a:

- **platformPrivateKey**: used for routing. (The name platform feels very weird actually, maybe we should rename it to WorkerKindPrivateKey?) You don't have to provide the public key, because it can be generated from the private one. The public one that's used for routing, but you configure it with the private key, because that's used in the communication as described in [Client-Worker Communication](#client-worker-communication-not-trusting-the-scheduler))
- **clientCertificateAuthority**: the public-key-inside-certificate that has signed all trustworthy clients' public key certificates.

Because bonanza_builder also is a client, it is additionally configured with:
- **executionClientCertificateChain**: the public-key-certificate that was signed by the certificate authority that configured the bonanza_worker that bonanza_builder wants to ask to execute jobs.
- **executionClientPrivateKey**: The corresponding private key. Once the public key is accepted, the private key is used to encrypt the client-worker communication as described in [Client-Worker Communication](#client-worker-communication-not-trusting-the-scheduler).

## What Storage and the Scheduler Can Observe

Encryption keeps the contents of objects, cache entries and actions confidential. It does not hide everything. This section lists what remains visible to the operator of the storage layer and of the scheduler, assuming that clients are configured with encrypting encoders, as bonanza_bazel always does.

### Tag Key Hashes Are Keyed Through the Encoders

Cache entries are stored under tags. A tag key hash is computed by `NewDecodableKeyHash()` in `pkg/model/tag/decodable_key_hash.go`: it takes the SHA-512 of a key message. The first 32 bytes are the tag key hash that is sent to storage. The bytes that follow are used as decoding parameters, which for the keyed AES-GCM-SIV encoder is the nonce with which the tagged object is encrypted. They are never sent to storage.

For the cache of evaluation results maintained by bonanza_builder, the key message is `LookupTagKeyData`. It references `ActionTagKeyData`, which embeds `CommonKeyData` (`pkg/proto/model/tag/tag.proto`). That message contains the configuration of the object encoders, including the encryption key (see how `commonTagKeyData` is constructed in `pkg/model/evaluation/executor.go`). The tag key hash is therefore a function of the encryption key, and acts as a keyed hash. A party that does not have the encryption key cannot compute the tag key hash of a key it guesses, cannot confirm a guess against a tag that is in storage, and cannot relate the tags of different keys to each other. There is no need to apply an HMAC on top.

This only holds if the encoders contain an encrypting encoder. bonanza_builder rejects unencrypted encoders unless `permit_unencrypted_binary_encoders` is set (`cmd/bonanza_builder/main.go`). The other user of tags is the scheduler, which stores statistics of previous executions (`pkg/scheduler/initialsizeclass/feedback_driven_analyzer.go`). The encoders of those tags are provided by the scheduler's operator, and are permitted to be unencrypted (`cmd/bonanza_scheduler/main.go`). Apart from the encoders, the signature public key and the reference format, their key message consists of the platform's public key and the action's stable fingerprint, all of which are visible to the scheduler.

### What the Storage Layer Sees

Objects consist of a header holding their outgoing references, followed by the encoded payload (`pkg/storage/object/reference_format.go`). Only the payload is encrypted. A reference (`pkg/storage/object/local_reference.go`) contains the SHA-256 hash of the encoded object, its size, its height in the graph of objects, its degree (number of outgoing references), and the maximum total size of its parents. As a result, any copy of storage reveals:

- **The shape of the graph of objects.** Which objects reference which, and how deep the graph below each object is. This is needed for leases and for checking whether a graph of objects is complete.
- **Object sizes.** Payloads are padded using PADMÉ before encryption (`pkg/model/encoding/encrypting_deterministic_binary_encoder.go`), so sizes are only revealed approximately.
- **Equality of objects.** Objects are encrypted deterministically, using AES-GCM-SIV with a fixed nonce. Identical plaintexts encrypted with the same key yield identical objects, and therefore identical references. This is what allows deduplication. Lookup results that bonanza_builder stores under tags are encrypted in keyed mode instead (`pkg/model/encoding/encrypting_keyed_binary_encoder.go`), using the decoding parameters derived from the tag key as the nonce.
- **Tags.** Each tag record holds the Ed25519 public key with which it was signed, the tag key hash, the reference of the object it refers to, a timestamp, the signature and a lease (`pkg/storage/tag/local/block_device_backed_tag_record_array.go`, `pkg/storage/tag/signed_value.go`). Storage can tell which tags were written by the same signing key, and when.

An operator of the storage layer can additionally observe requests as they happen (`pkg/proto/storage/object/object.proto`, `pkg/proto/storage/dag/dag.proto`, `pkg/proto/storage/tag/tag.proto`): which objects are uploaded and downloaded, which tags are resolved, whether they were found and complete, which tags are updated, and when. This allows inferring which objects and tags are used together, such as all of the cache entries consulted by a single build, and how many of them a change to the sources caused to be recomputed.

None of this reveals the contents of objects, the keys of cache entries, or their values.

### What the Scheduler Sees

An action submitted to the scheduler (`pkg/proto/encryptedaction/encryptedaction.proto`) contains the following fields in plain text:

- the public key of the platform on which it needs to run, which the scheduler needs for routing;
- the client's certificate chain;
- the nonce;
- additional data consisting of a stable fingerprint and the execution timeout, which the scheduler uses to choose a size class and to enforce the timeout.

The remainder of the action is encrypted using a key that is derived from the client's and the worker's keys. The scheduler sees the size of the ciphertext, when actions are submitted, which worker executes them, how long they take, and whether they succeeded, timed out or failed (`pkg/proto/remoteworker/remoteworker.proto`). From workers it also learns their IDs, size classes and the platform public keys whose private keys they can prove to possess.

The stable fingerprint is chosen by the client. For actions that run commands it is the SHA-256 of the reference of the command (`pkg/model/analysis/raw_action_result.go`). For fetching files over HTTP it is the SHA-256 of the URLs to fetch (`pkg/model/analysis/http_file_contents.go`). As the latter is not keyed, the scheduler can confirm a guess of the URLs being fetched. bonanza_bazel sets no stable fingerprint when submitting builds to bonanza_builder.

Clients currently always encrypt actions using an all-zero nonce (`pkg/encryptedaction/action.go`). This permits the scheduler to deduplicate identical actions that are in flight, which it does by hashing the action as a whole (`pkg/scheduler/in_memory_build_queue.go`). It also means that the scheduler can tell when the same client submits the same action to the same platform more than once. Because the encryption key is derived from both the client's and the platform's keys, actions of different clients cannot be correlated this way. Events sent by workers back to clients are encrypted using random nonces (`pkg/encryptedaction/event_encoder.go`).

## Reference Notes

### Cryptography Notes for Non-Experts

- All keys you have to provide in Bonanza configuration files are allowed to be X25519 keys, Ed25519 keys, or NIST curves.
- There are various practical limitations to embedding X25519 public keys in X.509 certificates. For example, it's not possible to create Certificate Signing Requests for them. OpenSSL is also unable to generate such certificates. This is why we also support Ed25519. However, Elliptic-curve Diffie–Hellman key agreement does not work directly with Ed25519 keys, as they use different mathematical operations (Edwards curves vs Montgomery curves). While you can mathematically derive an X25519 key from an Ed25519 key, this creates practical challenges for certificate generation workflows. Bonanza performs this conversion when provided an Ed25519 key and needs to generate a shared secret, but using X25519 keys directly is often more straightforward for this use case. 
- The strings you see with "-------- BEGIN PRIVATE KEY -------" are called PEM blocks. Most languages have support for parsing them. They can contain public keys, private keys, certificates and probably more. Bonanza configuration files take PEM blocks because it's convenient in a text editor.
- All crypto primitives also have raw binary representation.
- DER format is a binary representation that includes metadata about what it is that the bytes mean. For instance they can say "this is an Ed25519 private key". The Bonanza binary protocol typically uses DER encoding when it sends crypto primitives over the wire.
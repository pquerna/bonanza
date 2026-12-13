# Building bb-storage using Bonanza

Even though Bonanza should eventually become usable to build arbitrary
Bazel projects, we're currently mostly just aiming to get bb-storage
built. This document explains how to do this yourself, which is useful
for getting an idea of how Bonanza works.

## Step 1: Getting a patched version of bb-storage

A version of bb-storage that contains a number of local changes to
support building with Bonanza can be obtained as follows:

```sh
git clone git@github.com:buildbarn/bb-storage.git
cd bb-storage
git checkout eschouten/bonanza
```

Be sure to run a `git diff main...` to get an idea of the kinds of
changes that had to be made to support Bonanza.

## Step 2: Extending your `~/.bazelrc`

Let's extend our `~/.bazelrc`, so that we can use `--config=bonanza` to
perform builds against a locally running Bonanza cluster. Below is a
description of the flags to add, and an explanation of what they do.
Make sure to adjust any paths as needed (or change your username to
`ed`).

```
# Like Bazel, Bonanza has --remote_cache and --remote_executor flags.
# However, unlike Bazel they can't point to REv2 servers. Bonanza uses
# its own storage and execution protocols.
common:bonanza --remote_cache=unix:///Users/ed/bonanza_demo/bonanza_storage_frontend.sock
common:bonanza --remote_executor=unix:///Users/ed/bonanza_demo/bonanza_scheduler_clients.sock

# Bonanza supports encrypting CAS objects using AES. The keys are
# derived from a seed that is generated client side. A separate key is
# derived for each kind of object (files, directories, analysis
# results, etc.), and these keys are passed along to the cluster when a
# build is kicked off. If you change this seed, you are effectively
# busting the entire cache.
#
# The seed must be base64 encoded and at least 16 bytes in size, but
# using 32 random bytes is recommended. Generate your own, as opposed to
# using the one below: head -c 32 /dev/urandom | base64
common:bonanza --remote_encryption_seed=3njt9k7EEh+PgsV5Y14XNtJfSTQrWcdiYBdEvJCuN1s=

# Analysis and orchestration of the build takes place on a process named
# bonanza_builder. Even though it does not run any build actions, it is
# modeled as a special kind of worker. This means that to kick off
# builds, we go through the bonanza_scheduler.
#
# Whereas REv2 identifies different types of workers by key-value pairs
# called platform properties, Bonanza requires that each type of worker
# has an elliptic-curve private key. Clients can use the corresponding
# public key to route requests. The key below is the public key
# corresponding to the private key used by the demo deployment.
#
# In production you should obviously generate your own key pair. This
# can be done by running the following commands:
#
#     openssl genpkey -algorithm x25519 -out private.pem
#     openssl pkey -in private.pem -pubout -out public.pem
common:bonanza --remote_executor_builder_pkix_public_key=MCowBQYDK2VuAyEAE+onXE9lGj+1ykKMdYJ7ORbbGvDg6mXwX9H90afmdDI=

# Fetching of file from Bazel Central Registry and other locations takes
# place on a process named bonanza_fetcher. For this process we also
# need to provide the public key, so that bonanza_builder is capable of
# sending requests to it.
common:bonanza --remote_executor_fetcher_pkix_public_key=MCowBQYDK2VuAyEA4TFZl07r2DStbhdLuI3C6zU36syOXo0K9WXFOthelW4=

# bonanza_builder only accepts build requests that are accompanied with
# a trusted X.509 certificate. We also need to provide the private key
# that corresponds to the elliptic-curve public key in the certificate,
# as that is used to encrypt the build request, so that only
# bonanza_builder (and not bonanza_scheduler itself) can read it.
#
# In production you should obviously set up your own certificate
# infrastructure. This demo deployment uses a self-signed certificate
# that was generated as follows:
#
#     openssl req \
#         -x509 -newkey ed25519 -sha256 \
#         -keyout bonanza_bazel.key.pem \
#         -out bonanza_bazel.cert.pem \
#         -days 10000 -subj "/" -nodes
common:bonanza --remote_executor_client_private_key=/Users/ed/projects/bonanza/deployments/demo/bonanza_bazel.key.pem
common:bonanza --remote_executor_client_certificate_chain=/Users/ed/projects/bonanza/deployments/demo/bonanza_bazel.cert.pem

# bonanza_credential_service hands credentials for private hosts to
# fetchers on behalf of builds. A build obtains a grant from it, for
# which bonanza_bazel needs to identify itself. In this demo deployment
# it does so with a demo token, returned by a credential helper. In CI,
# a credential helper could return the CI job's OpenID Connect token
# instead. The demo's helper only returns the token for the credential
# service. Credentials for hosts listed with --credential_host are
# obtained from a credential helper that returns any for the host, or
# otherwise read from ~/.netrc, and handed to the credential service.
common:bonanza --credential_service=unix:///Users/ed/bonanza_demo/bonanza_credential_service.sock
common:bonanza --credential_helper=/Users/ed/projects/bonanza/deployments/demo/credential_helper.sh

# The bazel_tools, builtins_bzl and builtins_core modules contain
# Starlark code that Bonanza uses to provide functionality that Bazel
# implements natively (e.g., DefaultInfo, filegroup(), cc_binary()).
# These modules are embedded into bonanza_bazel. When making changes to
# them, they can be replaced with copies stored on the local system:
#
#     common:bonanza --override_module=builtins_core=/Users/ed/projects/bonanza/pkg/bazelclient/embeddedmodules/builtins_core

# bonanza_builder does not launch any subprocesses, meaning that it is
# incapable of running any repository rules itself. It uses remote
# execution to run these, meaning we need to describe the platform of
# the workers to use. There is no requirement that this platform is
# compatible with the one running bonanza_bazel or bonanza_builder.
#
# --repo_platform_exec_pkix_public_key contains the elliptic-curve
# public key that identifies the type of worker.
# --repo_platform_os_arch and --repo_platform_os_name control the
# values of repository_ctx.os.arch and repository_ctx.os.name (and
# their module_ctx.os counterparts) that can be accessed by the
# implementations of repository rules and module extensions.
#
# This also ends up controlling what @platforms//host looks like. This
# means that if bonanza_bazel is run on Windows, bonanza_builder is run
# on Linux, and the --repo_platform_* flags describe workers running
# macOS, the build is expected to behave as if it is run on macOS.
#
# Repository rules run commands using the tools installed on these
# workers. Notably, git_repository() requires Git 2.49 or later, as it
# uses "git clone --revision".
common:bonanza --repo_platform_exec_pkix_public_key=MCowBQYDK2VuAyEAM6QayAzb9lMiEsUBmrMV3ICThaM5NLGv0QnyC3H9hWw=
common:bonanza --repo_platform_os_arch=aarch64
common:bonanza "--repo_platform_os_name=mac os x"

# Environment variables of module extensions and repository rules, and
# of the commands they run. Only the variables listed here are
# provided. Many rulesets expect PATH to be set. As these commands run
# on the workers described above, set it to a value that is valid on
# those systems, as opposed to the one of the system running
# bonanza_bazel.
#
# Many rulesets also expect HOME to be set. The workers of the demo
# deployment set it to the home directory of the user running the
# commands. This only affects the commands run through execute(), not
# the values returned by getenv() and repository_ctx.os.environ.
common:bonanza --repo_env=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin

# Just like Buildbarn, Bonanza comes with a web service named
# bonanza_browser that can be used to inspect objects in storage. By
# setting this flag to the address of this service, bonanza_bazel is
# capable of emitting clickable links in its terminal output.
#
# This option should only be enabled if your terminal supports "OSC 8"
# style hyperlinks. https://github.com/Alhadis/OSC8-Adoption/
common:bonanza --browser_url=http://localhost:9982/
```

Notice how bb-storage's `platforms/BUILD.bazel` contains some
`platform()` targets whose `exec_properties` contain a
`pkix_public_key` property. This property is specific to Bonanza. It
contains the elliptic-curve public key that identifies the type of
worker on which actions are executed. All other properties are ignored.

# Step 3: Build and install bonanza\_bazel

In order to launch builds, we need to install Bonanza's command line
utility. This can be done as follows:

```sh
install -m 555 \
    $(bazel run --run_under echo //cmd/bonanza_bazel) \
    /usr/local/bin/bonanza_bazel
```

# Step 4: Launch the demo cluster

A demo cluster can be launched on your local system by running the
following command:

```sh
bazel run //deployments/demo
```

This ends up launching a bunch of processes:

```
$ ps u | grep -e '\<bonanza_' -e '\<bb_' | sort -k 11
ed   38907   0.0  0.0 416177744  30368 s002  S+    2:09PM   0:00.03 /.../cmd/bonanza_builder/bonanza_builder_/bonanza_builder ...
ed   38914   0.0  0.0 411957840  24704 s002  S+    2:09PM   0:00.03 /.../cmd/bonanza_scheduler/bonanza_scheduler_/bonanza_scheduler ...
ed   38904   0.0  0.0 411949360  25056 s002  S+    2:09PM   0:00.03 /.../cmd/bonanza_storage_frontend/bonanza_storage_frontend_/bonanza_storage_frontend ...
ed   38869   0.0  0.0 411890496  21040 s002  S+    2:09PM   0:00.02 /.../cmd/bonanza_storage_shard/bonanza_storage_shard_/bonanza_storage_shard ...
ed   38870   0.0  0.0 411943392  23280 s002  S+    2:09PM   0:00.03 /.../cmd/bonanza_storage_shard/bonanza_storage_shard_/bonanza_storage_shard ...
ed   38872   0.0  0.0 411899968  21552 s002  S+    2:09PM   0:00.02 /.../cmd/bonanza_storage_shard/bonanza_storage_shard_/bonanza_storage_shard ...
ed   38874   0.0  0.0 411916352  22624 s002  S+    2:09PM   0:00.03 /.../cmd/bonanza_storage_shard/bonanza_storage_shard_/bonanza_storage_shard ...
ed   38877   0.0  0.0 411909184  21920 s002  S+    2:09PM   0:00.02 /.../cmd/bonanza_storage_shard/bonanza_storage_shard_/bonanza_storage_shard ...
ed   38881   0.0  0.0 411914624  22464 s002  S+    2:09PM   0:00.02 /.../cmd/bonanza_storage_shard/bonanza_storage_shard_/bonanza_storage_shard ...
ed   38890   0.0  0.0 411916368  22736 s002  S+    2:09PM   0:00.03 /.../cmd/bonanza_storage_shard/bonanza_storage_shard_/bonanza_storage_shard ...
ed   38898   0.0  0.0 411917136  22832 s002  S+    2:09PM   0:00.03 /.../cmd/bonanza_storage_shard/bonanza_storage_shard_/bonanza_storage_shard ...
ed   38922   0.0  0.1 412952448  35936 s002  S+    2:09PM   0:00.05 /.../cmd/bonanza_worker/bonanza_worker_/bonanza_worker ...
ed   38936   0.0  0.0 411851360  23920 s002  S+    2:09PM   0:00.03 /.../external/com_github_buildbarn_bb_remote_execution+/cmd/bb_runner/bb_runner_/bb_runner ...
```

Notice how bonanza\_worker still has the same architecture as Buildbarn,
where it uses a separate runner process to actually launch build
actions. In fact, it is still the same protocol for this, meaning that
the demo deployment also runs a stock copy of bb\_runner coming from the
bb-remote-execution repository.

# Step 5: Run the actual build

Now that we've spun up a cluster, go to the bb-storage checkout we
created previously. In there, you can run a command like the following
to build it:

```sh
bonanza_bazel build --config=bonanza //cmd/bb_storage
```

Enjoy!

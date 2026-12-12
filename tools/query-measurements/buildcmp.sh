#!/bin/bash
# buildcmp.sh <outdir>: query vs build of the same targets, and how each reuses the other's work.
set -u
O=$1; Q=/home/user/qm; W=$Q/bb-storage; BZ=$Q/bin/bonanza_bazel; F=pkg/util/BUILD.bazel
mkdir -p $O
# The exec platform of bb-storage is macOS/arm64 (the demo worker of the Bonanza author); the worker here is linux/x86_64.
plat() { (cd $W && sed -i "s|@platforms//os:osx|@platforms//os:linux|; s|@platforms//cpu:aarch64|@platforms//cpu:x86_64|" tools/platforms/BUILD.bazel); }
plat
edit() { sed -i 's|^    name = "util",$|    name = "util",\n    tags = ["qm-edit"],|' $W/$F; grep -c qm-edit $W/$F; }
revert() { (cd $W && git checkout -q -- $F); }
run() { timeout 5400 python3 $Q/sh/qrun.py $O "$1" $BZ $W "${@:2}" 2>&1 | tail -1; }
# A: build first, then query
revert; $Q/sh/cluster.sh fresh
run A.build_cold build --keep_going //cmd/bb_storage
run A.build_warm build --keep_going //cmd/bb_storage
run A.query_after_build query "deps(//cmd/bb_storage)"
run A.query_all_after_build query "//..."
edit >/dev/null
run A.build_edit build --keep_going //cmd/bb_storage
run A.query_edit_after_build query "deps(//cmd/bb_storage)"
revert
# B: query first, then build
$Q/sh/cluster.sh fresh
run B.query_cold query "deps(//cmd/bb_storage)"
run B.build_after_query build --keep_going //cmd/bb_storage
# C: build the universe used for deps_all (//... minus //tools, //:*, container targets)
revert; $Q/sh/cluster.sh fresh
run C.build_all_cold build --keep_going //pkg/... //internal/... //cmd/bb_storage //cmd/bb_copy //cmd/partition_ephemeral_disks //cmd/sync_jwks_to_configmap
run C.build_all_warm build --keep_going //pkg/... //internal/... //cmd/bb_storage //cmd/bb_copy //cmd/partition_ephemeral_disks //cmd/sync_jwks_to_configmap
run C.query_deps_all_after_build query --noimplicit_deps 'deps(//pkg/... + //internal/... + //cmd/... except filter("_container", //cmd/...))'
edit >/dev/null
run C.build_all_edit build --keep_going //pkg/... //internal/... //cmd/bb_storage //cmd/bb_copy //cmd/partition_ephemeral_disks //cmd/sync_jwks_to_configmap
revert
$Q/sh/cluster.sh stop
(cd $W && git checkout -q -- tools/platforms/BUILD.bazel)
echo BUILDCMPDONE

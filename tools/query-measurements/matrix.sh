#!/bin/bash
# matrix.sh <outdir> : every query cold (fresh cluster), warm (repeat), after a one-line BUILD edit, warm again after the edit.
set -u
O=$1; Q=/home/user/qm; W=$Q/bb-storage; BZ=$Q/bin/bonanza_bazel; F=pkg/util/BUILD.bazel
mkdir -p $O
edit() { sed -i 's|^    name = "util",$|    name = "util",\n    tags = ["qm-edit"],|' $W/$F; grep -c qm-edit $W/$F; }
revert() { (cd $W && git checkout -q -- $F); }
run() { timeout 3600 python3 $Q/sh/qrun.py $O "$1" $BZ $W "${@:2}" 2>&1 | tail -1; }
QUERIES=(
  "all|//..."
  "deps_bbs|deps(//cmd/bb_storage)"
  "deps_all|deps(//...)"
  "deps_bbs_2|deps(//cmd/bb_storage, 2)"
  "rdeps_blobstore|rdeps(//..., //pkg/blobstore:blobstore)"
  "kind_lib|kind(go_library, deps(//cmd/bb_storage))"
  "except|deps(//cmd/...) except deps(//pkg/...)"
)
for e in "${QUERIES[@]}"; do
  n=${e%%|*}; q=${e#*|}
  revert; $Q/sh/cluster.sh fresh
  run "$n.cold" query "$q"
  run "$n.warm" query "$q"
  edit >/dev/null; run "$n.edit" query "$q"
  run "$n.edit_warm" query "$q"
  revert
done
$Q/sh/cluster.sh stop
echo MATRIXDONE

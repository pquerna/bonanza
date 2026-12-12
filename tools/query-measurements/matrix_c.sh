#!/bin/bash
# matrix_c.sh <outdir>: cold/warm/edit for the queries that need --noimplicit_deps and no container targets.
set -u
O=$1; Q=/home/user/qm; W=$Q/bb-storage; BZ=$Q/bin/bonanza_bazel; F=pkg/util/BUILD.bazel
mkdir -p $O
edit() { sed -i 's|^    name = "util",$|    name = "util",\n    tags = ["qm-edit"],|' $W/$F; grep -c qm-edit $W/$F; }
revert() { (cd $W && git checkout -q -- $F); }
run() { timeout 3600 python3 $Q/sh/qrun.py $O "$1" $BZ $W "${@:2}" 2>&1 | tail -1; }
U='//pkg/... + //internal/... + //cmd/... except filter("_container", //cmd/...)'
QS=("deps_all|deps($U)" "rdeps|rdeps($U, //pkg/blobstore:blobstore)" "except|deps(//cmd/... except filter(\"_container\", //cmd/...)) except deps(//pkg/...)")
for e in "${QS[@]}"; do n=${e%%|*}; q=${e#*|}
  revert; $Q/sh/cluster.sh fresh
  run "$n.cold" query --noimplicit_deps "$q"
  run "$n.warm" query --noimplicit_deps "$q"
  edit >/dev/null; run "$n.edit" query --noimplicit_deps "$q"
  run "$n.edit_warm" query --noimplicit_deps "$q"
  revert
done
$Q/sh/cluster.sh stop
echo MATRIXDONE

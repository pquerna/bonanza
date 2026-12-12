#!/bin/bash
# pass2.sh <outdir>: query evaluation with packages/targets already loaded ("evaluation only"): warm up with
# deps(U) and deps(//cmd/bb_storage), then run each query once with an inner pattern changed by "- //doc/..."
# (a directory without packages), so that no QueryExpansion key is shared with the warm-up. Builder CPU profiles
# (consecutive 5 s) per query. Then unsupported-operator probes.
set -u
O=$1; Q=/home/user/qm; W=$Q/bb-storage; BZ=$Q/bin/bonanza_bazel
mkdir -p $O; (cd $W && git checkout -q -- pkg/util/BUILD.bazel)
run() { timeout 3600 python3 $Q/sh/qrun.py $O "$1" $BZ $W "${@:2}" 2>&1 | tail -1; }
prun() {
  local n=$1; shift
  python3 $Q/sh/qrun.py $O "$n" $BZ $W "$@" > $O/$n.json 2>&1 & local P=$!; local k=0
  while kill -0 $P 2>/dev/null; do curl -s --noproxy '*' -m 20 -o $O/$n.cpu$k.pb.gz "http://127.0.0.1:9980/debug/pprof/profile?seconds=5"; k=$((k+1)); done
  wait $P; tail -1 $O/$n.json
}
U='//pkg/... + //internal/... + //cmd/... except filter("_container", //cmd/...)'
UD='//pkg/... - //doc/... + //internal/... + //cmd/... except filter("_container", //cmd/...)'
$Q/sh/cluster.sh fresh
run warmup.deps_all query --noimplicit_deps "deps($U)"
run warmup.deps_bbs query "deps(//cmd/bb_storage)"
prun ev.all query "//... - //doc/..."
prun ev.deps_bbs query "deps(//cmd/bb_storage - //doc/...)"
prun ev.deps_bbs_2 query "deps(//cmd/bb_storage - //doc/..., 2)"
prun ev.kind_lib query "kind(go_library, deps(//cmd/bb_storage - //doc/...))"
prun ev.deps_all query --noimplicit_deps "deps($UD)"
prun ev.rdeps query --noimplicit_deps "rdeps($UD, //pkg/blobstore:blobstore)"
prun ev.except query --noimplicit_deps "deps(//cmd/... - //doc/... except filter(\"_container\", //cmd/...)) except deps(//pkg/... - //doc/...)"
for e in "somepath|somepath(//cmd/bb_storage, //pkg/util)" "allpaths|allpaths(//cmd/bb_storage, //pkg/util)" \
         "buildfiles|buildfiles(//cmd/bb_storage)" "loadfiles|loadfiles(//cmd/bb_storage)" \
         "same_pkg_direct_rdeps|same_pkg_direct_rdeps(//pkg/util)" "rbuildfiles|rbuildfiles(//pkg/util:BUILD.bazel)" \
         "allrdeps|allrdeps(//pkg/util)" "tests|tests(//pkg/util/...)" "attr|attr(visibility, public, //pkg/util:all)" \
         "filter|filter('blobstore', //pkg/...)" "labels|labels(deps, //cmd/bb_storage)" "siblings|siblings(//pkg/util)" \
         "some|some(//pkg/...)" "visible|visible(//cmd/bb_storage, //pkg/...)" "rdeps_depth|rdeps(//cmd/... except filter(\"_container\", //cmd/...), //pkg/util, 1)" \
         "intersect|deps(//cmd/bb_storage) intersect //pkg/blobstore/..." "let|let v = //pkg/util in deps(\$v)" \
         "deps_implicit_all|deps($U)" ; do
  run "probe.${e%%|*}" query "${e#*|}"
done
$Q/sh/cluster.sh stop
echo PASS2DONE

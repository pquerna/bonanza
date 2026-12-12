#!/bin/bash
# profile.sh <outdir>: CPU profile of the builder (and frontend, shard0) during a cold deps(//...).
set -u
O=$1; Q=/home/user/qm; W=$Q/bb-storage; BZ=$Q/bin/bonanza_bazel
mkdir -p $O; (cd $W && git checkout -q -- pkg/util/BUILD.bazel)
$Q/sh/cluster.sh fresh
python3 $Q/sh/qrun.py $O prof.cold $BZ $W query --noimplicit_deps 'deps(//pkg/... + //internal/... + //cmd/... except filter("_container", //cmd/...))' > $O/prof.cold.json 2>&1 &
P=$!
k=0
while kill -0 $P 2>/dev/null; do
  for pp in builder:9980 frontend:9981 shard0:9990; do
    curl -s --noproxy '*' -m 40 -o $O/cpu$k.${pp%%:*}.pb.gz "http://127.0.0.1:${pp##*:}/debug/pprof/profile?seconds=10" &
  done
  wait $(jobs -p | grep -v "^$P$") 2>/dev/null; k=$((k+1))
done
wait $P
curl -s --noproxy '*' -m 60 -o $O/allocs.builder.pb.gz http://127.0.0.1:9980/debug/pprof/allocs
(cd $W && sed -i 's|^    name = "util",$|    name = "util",\n    tags = ["qm-edit"],|' pkg/util/BUILD.bazel)
python3 $Q/sh/qrun.py $O prof.edit $BZ $W query --noimplicit_deps 'deps(//pkg/... + //internal/... + //cmd/... except filter("_container", //cmd/...))' > $O/prof.edit.json 2>&1
(cd $W && git checkout -q -- pkg/util/BUILD.bazel)
$Q/sh/cluster.sh stop
B=$Q/bin/demo.runfiles/_main/cmd
go tool pprof -proto $B/bonanza_builder/bonanza_builder_/bonanza_builder $O/cpu[0-9]*.builder.pb.gz > $O/cpu_builder.pb.gz 2>/dev/null
go tool pprof -top -nodecount=60 $B/bonanza_builder/bonanza_builder_/bonanza_builder $O/cpu_builder.pb.gz > $O/cpu_builder.top.txt 2>&1
go tool pprof -top -cum -nodecount=100 $B/bonanza_builder/bonanza_builder_/bonanza_builder $O/cpu_builder.pb.gz > $O/cpu_builder.cum.txt 2>&1
echo PROFDONE

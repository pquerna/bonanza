#!/bin/bash
# cluster.sh start|stop|fresh   (fresh = stop, wipe state, start)
set -u
G=/home/user/qm/bin; S=/root/bonanza_demo; Q=/home/user/qm
stop() { pkill -f "$G/demo"; for i in $(seq 1 30); do pgrep -f "$G/demo" >/dev/null || break; sleep 1; done
  pkill -9 -f "$G/demo"; sleep 1; fusermount -u $S/bonanza_worker_mount 2>/dev/null; umount $S/bonanza_worker_mount 2>/dev/null; true; }
start() {
  nohup setsid $Q/sh/run_cluster.sh $G >> $Q/cluster.log 2>&1 < /dev/null & disown
  for i in $(seq 1 90); do curl -s --noproxy '*' -m 2 -o /dev/null http://127.0.0.1:9980/metrics && curl -s --noproxy '*' -m 2 -o /dev/null http://127.0.0.1:9993/metrics && break; sleep 1; done
  sleep 10; echo "cluster up: $(pgrep -f "$G/demo" | wc -l) processes"; }
case $1 in
  stop) stop;;
  start) start;;
  fresh) stop; rm -rf $S; start;;
esac

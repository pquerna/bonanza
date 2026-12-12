#!/usr/bin/env python3
"""Run one bonanza_bazel command against the demo cluster and record measurements.

usage: qrun.py <outdir> <name> <bonanza_bazel> <workspace> <command> [args...]

Records: wall time, time to first stdout line, stdout line count, exit code,
CPU time (utime+stime, from /proc) per cluster process before/after, and
Prometheus metrics of the builder, frontend and shards before/after.
Appends a JSON line to <outdir>/runs.jsonl.
"""
import json, os, resource, subprocess, sys, time, urllib.request, glob

out, name, bz, ws, cmd = sys.argv[1:6]
extra = sys.argv[6:]
S = '/root/bonanza_demo'
K = '/home/user/bonanza/deployments/demo'
flags = [
    f'--remote_cache=unix://{S}/bonanza_storage_frontend.sock',
    f'--remote_executor=unix://{S}/bonanza_scheduler_clients.sock',
    '--remote_encryption_seed=3njt9k7EEh+PgsV5Y14XNtJfSTQrWcdiYBdEvJCuN1s=',
    '--remote_executor_builder_pkix_public_key=MCowBQYDK2VuAyEAE+onXE9lGj+1ykKMdYJ7ORbbGvDg6mXwX9H90afmdDI=',
    '--remote_executor_fetcher_pkix_public_key=MCowBQYDK2VuAyEA4TFZl07r2DStbhdLuI3C6zU36syOXo0K9WXFOthelW4=',
    f'--remote_executor_client_private_key={K}/bonanza_bazel.key.pem',
    f'--remote_executor_client_certificate_chain={K}/bonanza_bazel.cert.pem',
    '--repo_platform_exec_pkix_public_key=MCowBQYDK2VuAyEAM6QayAzb9lMiEsUBmrMV3ICThaM5NLGv0QnyC3H9hWw=',
    '--repo_platform_os_arch=amd64', '--repo_platform_os_name=linux',
    '--repo_env=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin',
    '--repo_env=HTTPS_PROXY=' + os.environ.get('HTTPS_PROXY', ''),
    '--repo_env=GIT_SSL_CAINFO=/root/.ccr/ca-bundle.crt',
    '--color=no',
]
PORTS = {'builder': 9980, 'frontend': 9981, 'shard0': 9990, 'shard1': 9991, 'shard2': 9992, 'shard3': 9993}
TICK = os.sysconf('SC_CLK_TCK')


def procs():
    """CPU seconds per cluster process name (summed over instances), incl. reaped children."""
    r = {}
    for p in glob.glob('/proc/[0-9]*'):
        try:
            exe = os.readlink(p + '/exe')
            st = open(p + '/stat').read().rsplit(')', 1)[1].split()
        except OSError:
            continue
        b = os.path.basename(exe)
        if not (b.startswith('bonanza_') or b == 'bb_runner'):
            continue
        if b == 'bonanza_bazel':
            continue
        if b == 'bonanza_storage_shard':
            # distinguish shards by SHARD env var
            try:
                env = open(p + '/environ', 'rb').read().split(b'\0')
                sh = [e for e in env if e.startswith(b'SHARD=')]
                b = 'shard' + sh[0][6:].decode()
            except Exception:
                pass
        # utime, stime, cutime, cstime
        r[b] = r.get(b, 0) + sum(int(x) for x in st[11:15]) / TICK
    return r


def machine():
    f = open('/proc/stat').readline().split()
    return sum(int(x) for x in f[1:8]) / TICK - int(f[4]) / TICK  # busy (excl idle)


def metrics(tag):
    for n, port in PORTS.items():
        try:
            data = urllib.request.build_opener(urllib.request.ProxyHandler({})).open(
                f'http://127.0.0.1:{port}/metrics', timeout=30).read()
        except Exception as e:
            data = f'# error {e}\n'.encode()
        open(f'{out}/{name}.{tag}.{n}.prom', 'wb').write(data)


os.makedirs(out, exist_ok=True)
metrics('before')
c0, m0 = procs(), machine()
argv = [bz, cmd] + flags + extra
t0 = time.monotonic()
p = subprocess.Popen(argv, cwd=ws, stdout=subprocess.PIPE, stderr=open(f'{out}/{name}.stderr', 'wb'))
first = None
n = 0
with open(f'{out}/{name}.stdout', 'wb') as f:
    for line in p.stdout:
        if first is None:
            first = time.monotonic() - t0
        n += 1
        f.write(line)
rc = p.wait()
ru = resource.getrusage(resource.RUSAGE_CHILDREN)
wall = time.monotonic() - t0
time.sleep(3)  # let in-flight uploads settle before reading counters
c1, m1 = procs(), machine()
metrics('after')
cpu = {k: round(c1.get(k, 0) - c0.get(k, 0), 2) for k in sorted(set(c0) | set(c1))}
rec = dict(name=name, cmd=cmd, args=extra, rc=rc, wall=round(wall, 2),
           first_line=None if first is None else round(first, 2), lines=n,
           cpu=cpu, machine_cpu=round(m1 - m0, 1), client_cpu=round(ru.ru_utime + ru.ru_stime, 2), t=time.strftime('%FT%TZ', time.gmtime()))
open(f'{out}/runs.jsonl', 'a').write(json.dumps(rec) + '\n')
print(json.dumps(rec))

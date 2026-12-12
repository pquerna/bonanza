#!/usr/bin/env python3
"""analyze.py <outdir> [names...]: per run, diff Prometheus counters before/after; print a table row per run."""
import json, re, sys, collections

O = sys.argv[1]
LINE = re.compile(r'^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{[^}]*\})?\s+(\S+)$')


def load(path):
    d = {}
    try:
        for l in open(path):
            m = LINE.match(l.strip())
            if m:
                d[(m.group(1), m.group(2) or '')] = float(m.group(3))
    except FileNotFoundError:
        pass
    return d


def diff(name, proc):
    a, b = load(f'{O}/{name}.before.{proc}.prom'), load(f'{O}/{name}.after.{proc}.prom')
    return {k: b[k] - a.get(k, 0) for k in b if b[k] - a.get(k, 0) != 0}


def lab(labels, key):
    m = re.search(key + r'="([^"]*)"', labels)
    return m.group(1) if m else None


def summarize(rec):
    n = rec['name']
    out = dict(rec)
    bd = diff(n, 'builder')
    comp = collections.Counter(); compsec = collections.Counter(); created = collections.Counter()
    for (m, l), v in bd.items():
        t = lab(l, 'type')
        t = t and t.replace('bonanza.model.analysis.', '').replace('.Key', '')
        if m == 'bonanza_evaluation_computations_total':
            comp[(t, lab(l, 'outcome'))] += v
        elif m == 'bonanza_evaluation_computation_seconds_total':
            compsec[(t, lab(l, 'outcome'))] += v
        elif m == 'bonanza_evaluation_keys_created_total':
            created[t] += v
    out['keys_created'] = int(sum(created.values()))
    out['computations'] = int(sum(comp.values()))
    out['restarts'] = int(sum(v for (t, o), v in comp.items() if o == 'missing_dependency'))
    out['qe_created'] = int(created['QueryExpansion'])
    out['qe_ok'] = int(comp[('QueryExpansion', 'ok')])
    out['qe_restarts'] = int(comp[('QueryExpansion', 'missing_dependency')])
    out['qe_failed'] = int(comp[('QueryExpansion', 'failed')])
    out['qe_seconds'] = round(sum(v for (t, o), v in compsec.items() if t == 'QueryExpansion'), 2)
    out['compute_seconds'] = round(sum(compsec.values()), 2)
    out['created_by_type'] = dict(created)
    out['comp_by_type'] = {f'{t}/{o}': int(v) for (t, o), v in comp.items()}
    out['compsec_by_type'] = {f'{t}': round(sum(v for (tt, o), v in compsec.items() if tt == t), 2) for t in created}
    fd = diff(n, 'frontend')
    g = collections.Counter()
    for (m, l), v in fd.items():
        if m == 'grpc_server_handled_total':
            g[f"{lab(l, 'grpc_method')}/{lab(l, 'grpc_code')}"] += v
    out['resolve_tag'] = int(g['ResolveTag/OK'] + g['ResolveTag/NotFound'])
    out['resolve_tag_hit'] = int(g['ResolveTag/OK'])
    out['download_object'] = int(sum(v for k, v in g.items() if k.startswith('DownloadObject')))
    out['upload_dags'] = int(sum(v for k, v in g.items() if k.startswith('UploadDags')))
    up = sum(v for (m, l), v in fd.items() if m == 'bonanza_object_uploader_contents_size_bytes_count')
    upb = sum(v for (m, l), v in fd.items() if m == 'bonanza_object_uploader_contents_size_bytes_sum')
    out['objects_written'] = int(up); out['bytes_written'] = int(upb)
    tags = 0
    for s in range(4):
        sd = diff(n, f'shard{s}')
        tags += sum(v for (m, l), v in sd.items() if m == 'grpc_server_handled_total' and lab(l, 'grpc_method') == 'UpdateTag')
    out['tags_written'] = int(tags)
    return out


recs = [json.loads(l) for l in open(f'{O}/runs.jsonl')]
names = sys.argv[2:]
rows = [summarize(r) for r in recs if not names or r['name'] in names]
json.dump(rows, open(f'{O}/summary.json', 'w'), indent=1)
hdr = ('run', 'rc', 'wall', '1st', 'lines', 'builder', 'frontend', 'shards', 'worker+runner', 'fetcher', 'client',
       'keys', 'comps', 'restarts', 'QE', 'QE ok', 'QE restarts', 'QE s', 'resolve', 'hit', 'dl', 'obj w', 'MB w', 'tags w')
print('| ' + ' | '.join(hdr) + ' |')
print('|' + '---|' * len(hdr))
for o in rows:
    c = o['cpu']
    sh = sum(v for k, v in c.items() if k.startswith('shard'))
    print('| ' + ' | '.join(str(x) for x in (
        o['name'], o['rc'], o['wall'], o['first_line'], o['lines'], c.get('bonanza_builder', 0), c.get('bonanza_storage_frontend', 0),
        round(sh, 1), round(c.get('bonanza_worker', 0) + c.get('bb_runner', 0), 1), c.get('bonanza_fetcher', 0), o.get('client_cpu'),
        o['keys_created'], o['computations'], o['restarts'], o['qe_created'], o['qe_ok'], o['qe_restarts'], o['qe_seconds'],
        o['resolve_tag'], o['resolve_tag_hit'], o['download_object'], o['objects_written'], round(o['bytes_written'] / 1e6, 1), o['tags_written'])) + ' |')

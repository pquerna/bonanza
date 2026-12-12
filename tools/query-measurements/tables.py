import json, sys
def load(d):
    return {r['name']: r for r in json.load(open(f'/home/user/qm/{d}/summary.json'))}
r1, r1c, r2, pr = load('r1'), load('r1c'), load('r2'), load('prof')
Q = [('`//...`', r1, 'all', ''), ('`deps(//cmd/bb_storage)`', r1, 'deps_bbs', ''), ('`deps(U)` †', r1c, 'deps_all', ''),
     ('`deps(//cmd/bb_storage, 2)`', r1, 'deps_bbs_2', ''), ('`rdeps(U, //pkg/blobstore:blobstore)` †', r1c, 'rdeps', ''),
     ('`kind(go_library, deps(//cmd/bb_storage))`', r1, 'kind_lib', ''), ('`deps(//cmd/... ‡) except deps(//pkg/...)` †', r1c, 'except', '')]
def sh(o): return round(sum(v for k, v in o['cpu'].items() if k.startswith('shard')), 1)
def wr(o): return round(o['cpu'].get('bonanza_worker', 0) + o['cpu'].get('bb_runner', 0), 1)
def row(label, o, phase):
    c = o['cpu']
    return '| %s | %s | %s | %s | %s | %.1f | %.1f | %.1f | %.1f | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d |' % (
        label, phase, o['rc'], o['wall'], o['lines'], c.get('bonanza_builder', 0), c.get('bonanza_storage_frontend', 0), sh(o), wr(o),
        o['keys_created'], o['computations'], o['restarts'], o['qe_created'], o['qe_ok'], o['qe_restarts'],
        o['resolve_tag'], o['resolve_tag_hit'], o['objects_written'], o['tags_written'])
H = '| query | run | rc | wall s | results | builder CPU s | frontend CPU s | shards CPU s | worker+runner CPU s | keys | ComputeValue calls | of which restarts | QE keys | QE computed | QE restarts | ResolveTag | hits | objects written | tags written |\n|' + '---|' * 20
print(H)
for label, d, n, _ in Q:
    for ph in ('cold', 'warm', 'edit', 'edit_warm'):
        print(row(label if ph == 'cold' else '', d[f'{n}.{ph}'], ph.replace('_', ' ')))
print()
print(H)
for n in ['warmup.deps_all', 'warmup.deps_bbs', 'ev.all', 'ev.deps_bbs', 'ev.deps_all', 'ev.deps_bbs_2', 'ev.rdeps', 'ev.kind_lib', 'ev.except']:
    print(row('`' + ' '.join(r2[n]['args']).replace('|', '\\|') + '`', r2[n], n.split('.')[0]))
print()
print(H)
for n in ['prof.cold', 'prof.edit']:
    print(row('`' + ' '.join(pr[n]['args']) + '`', pr[n], n.split('.')[1]))
print()
# failures with implicit deps (r1)
for n in ['deps_all.cold', 'deps_all.warm', 'rdeps_blobstore.cold', 'except.cold']:
    o = r1[n]; print(n, o['rc'], o['wall'], o['cpu'].get('bonanza_builder'), o['keys_created'])

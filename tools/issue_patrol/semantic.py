"""Bounded, in-memory source snapshots and a partial Go call graph."""
from collections import defaultdict
import hashlib
import json
from pathlib import Path, PurePosixPath
import re
import stat
import subprocess

import full_graph
import search_index

LIMIT = 2_000_000
MAX_TOTAL = 160_000_000
VERSION = 'go-types-v1'


def eligible(name, full=False):
    path = PurePosixPath(name)
    return (not path.is_absolute() and '..' not in path.parts and '\\' not in name and ':' not in name
            and not any(part.startswith('.') or part in ('node_modules', 'vendor') for part in path.parts)
            and not name.startswith(('tools/issue_patrol/', 'output/'))
            and ((full and full_graph.source(name)) or
                 (not name.startswith('backend/ent/') and path.name != 'wire_gen.go'
                  and (name in ('go.mod', 'backend/go.mod') or path.suffix in ('.go', '.ts', '.py', '.vue', '.sql')))))


def safe_read(root, name):
    p = root
    try:
        for part in PurePosixPath(name).parts:
            p = p / part
            info = p.lstat()
            if stat.S_ISLNK(info.st_mode) or getattr(info, 'st_file_attributes', 0) & stat.FILE_ATTRIBUTE_REPARSE_POINT:
                return None
        if not stat.S_ISREG(info.st_mode) or info.st_size > LIMIT or not p.resolve().is_relative_to(root):
            return None
        return p.read_bytes()
    except FileNotFoundError:
        return None  # deleted tracked file


class Worktree:
    def __init__(self, root, git, full=False):
        root = Path(root).resolve()
        def names(*flags):
            return {x.decode() for x in git(root, 'ls-files', '-z', *flags).split(b'\0') if x}
        tracked = names('--cached')
        new = names('--others', '--exclude-standard')
        self.files = {}
        digest = hashlib.sha256()
        total = skipped = 0
        for name in sorted(tracked | new):
            if not eligible(name, full):
                continue
            data = safe_read(root, name)
            if data is None or len(data) > LIMIT or b'\0' in data:
                skipped += 1
                continue
            total += len(data)
            if total > MAX_TOTAL:
                raise ValueError('source snapshot exceeds size limit')
            self.files[name] = data
            digest.update(name.encode() + b'\0' + hashlib.sha256(data).digest())
        self.identity = 'worktree-' + digest.hexdigest()
        self.stats = dict(files=len(self.files), untracked=len(new.intersection(self.files)), skipped=skipped)
        self.lower = {k: v.lower() for k, v in self.files.items() if eligible(k) and not k.endswith('go.mod')}
        self.index = search_index.SearchIndex(self.lower, full_graph.BASE / 'term-index') if full else None
        if self.index:
            self.stats['search_index'] = self.index.stats

    def search(self, needle):
        if self.index:
            return self.index.search(needle)
        return {name for name, data in self.lower.items() if needle in data}

    def show(self, repo, action, spec):
        revision, name = spec.split(':', 1)
        if action != 'show' or revision != self.identity:
            raise ValueError('expected frozen source')
        return self.files[name]


def pinned_files(repo, commit, git, full=False):
    """Only read regular blobs from the selected tree, without checkout filters."""
    entries = []
    total = 0
    for entry in git(repo, 'ls-tree', '-rlz', commit).split(b'\0'):
        if not entry:
            continue
        meta, name = entry.split(b'\t', 1)
        mode, kind, oid, size = meta.split()
        name = name.decode()
        if (mode.startswith(b'100') and kind == b'blob' and eligible(name, full)
                and full_graph.source(name) and int(size) <= LIMIT):
            total += int(size)
            entries.append((oid, name))
    if total > MAX_TOTAL:
        raise ValueError('Go snapshot exceeds size limit')
    result = subprocess.run(['git', '-C', str(repo), 'cat-file', '--batch'],
                            input=b''.join(oid + b'\n' for oid, _ in entries), capture_output=True, timeout=90)
    if result.returncode:
        raise RuntimeError('cannot load pinned blobs')
    pos = 0
    for oid, name in entries:
        end = result.stdout.index(b'\n', pos)
        actual, kind, size = result.stdout[pos:end].split()
        if actual != oid or kind != b'blob':
            raise ValueError('unexpected git blob')
        pos = end + 1
        yield name, result.stdout[pos:pos + int(size)]
        pos += int(size) + 1


class GoGraph:
    def __init__(self, files, executable):
        root = 'backend/' if 'backend/go.mod' in files else ''
        match = re.search(rb'(?m)^module\s+(\S+)', files.get(root + 'go.mod', b''))
        if not match:
            raise ValueError('expected backend/go.mod or go.mod')
        if str(executable) in ('docker', 'native'):
            data = full_graph.analyze(files, root, str(executable))
            self.initialize(files, data, data.pop('Files'), False)
            return
        sources = {k: v.decode('utf-8', 'replace') for k, v in files.items()
                   if k.startswith(root) and k.endswith('.go') and not k.endswith('_test.go')}
        payload = dict(Module=match[1].decode().strip('"'), Root=root, Files=sources)
        proc = subprocess.run([str(Path(executable).resolve(strict=True))], input=json.dumps(payload, ensure_ascii=False).encode(),
                              capture_output=True, timeout=120)
        if proc.returncode:
            raise RuntimeError('Go index failed')
        self.initialize(files, json.loads(proc.stdout), len(sources), True)

    def initialize(self, files, data, count, partial):
        self.functions = data.pop('Functions') or []
        edges = data.pop('Edges') or []
        self.stats = dict(data, files=count, functions=len(self.functions), edges=len(edges),
                          candidates=sum(e['Possible'] for e in edges), partial=partial)
        self.files = files
        self.by_path = defaultdict(list)
        self.incoming = defaultdict(list)
        self.outgoing = defaultdict(list)
        for i, f in enumerate(self.functions):
            self.by_path[f['Path']].append(i)
        for group in self.by_path.values():
            group.sort(key=lambda i: self.functions[i]['End'] - self.functions[i]['Start'])
        for e in edges:
            self.incoming[e['To']].append(e)
            self.outgoing[e['From']].append(e)

    def context(self, evidence, redact):
        result, seen = [], set()
        lines = {}
        def add(kind, index, line, related, resolution):
            f = self.functions[index]
            name = f['Path']
            key = (kind, index, line, related)
            if key in seen:
                return
            seen.add(key)
            if name not in lines:
                lines[name] = self.files[name].decode('utf-8', 'replace').splitlines()
            result.append(dict(path=name, line=line, snippet=redact(lines[name][line-1].strip())[:240],
                               kind=kind, relates_to=related, symbol=f['Name'], resolution=resolution))
        for hit in evidence:
            for i in self.by_path.get(hit['path'], []):
                f = self.functions[i]
                if not f['Start'] <= hit['line'] <= f['End']:
                    continue
                add('enclosing', i, f['Start'], f['Name'], 'declaration')
                for kind, edges in [('caller', self.incoming[i]), ('callee', self.outgoing[i])]:
                    for e in sorted(edges, key=lambda e: e['Possible']):
                        j = e['From'] if kind == 'caller' else e['To']
                        line = e['Line'] if kind == 'caller' else self.functions[j]['Start']
                        method = e.get('Method')
                        resolution = (method + '_candidate' if method in ('rta', 'cha') else
                                      'interface_candidate' if e['Possible'] else 'typed')
                        add(kind, j, line, f['Name'], resolution)
                break
        # Alternate directions so one high-fan-in function cannot exhaust the budget.
        buckets = [[r for r in result if r['kind'] == k] for k in ('enclosing', 'caller', 'callee')]
        ranked = [b[n] for n in range(12) for b in buckets if n < len(b)]
        return ranked[:12], len(result) > 12

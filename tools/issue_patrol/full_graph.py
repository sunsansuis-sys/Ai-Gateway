"""Reproducible, offline Go SSA analysis. Cache only graph metadata, never source."""
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tarfile
import tempfile
import time

BASE = Path(__file__).resolve().parents[2] / 'output/issue-patrol'
BINARY = BASE / 'bin/graph-ssa'
IMAGE = 'golang:1.27.4-alpine'
VERSION = 'ssa-linux-amd64-v1'


def source(name):
    path = name.removeprefix('backend/')
    return ((path.endswith('.go') and not path.endswith('_test.go')) or
            path in ('go.mod', 'go.sum', 'cmd/server/VERSION') or
            (path.startswith('migrations/') and path.endswith('.sql')) or
            re.fullmatch(r'internal/pkg/openai/(?:instructions[\w.]*\.txt|codex_gpt\w+\.json)', path) is not None)


def command(engine, binary):
    if engine == 'native':
        return [str(binary)]
    if engine != 'docker':
        raise ValueError('unknown SSA engine')
    return ['docker', 'run', '--rm', '--pull', 'never', '-i', '--network', 'none',
            '--memory', '6g', '--cpus', '4', '--cap-drop', 'ALL',
            '--security-opt', 'no-new-privileges', '-e', 'GOMEMLIMIT=4150MiB', '-e', 'GOMAXPROCS=4',
            '-v', str(binary) + ':/graph:ro', '-v', 'ai-gateway-test-gomod:/go/pkg/mod:ro',
            '-v', 'ai-gateway-test-gobuild:/root/.cache/go-build', IMAGE, '/graph']


def archive(files):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode='w') as tar:
        for name, data in sorted(files.items()):
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    return buf.getvalue()


def fingerprint(engine, binary):
    return VERSION + ':' + engine + ':' + hashlib.sha256(binary.read_bytes()).hexdigest()


def analyze(files, root, engine, cache=None, binary=None):
    started = time.monotonic()
    binary = (binary or BINARY).resolve(strict=True)
    cache = cache or BASE / 'ssa-cache'
    sources = {p[len(root):]: b for p, b in files.items() if p.startswith(root) and source(p)}
    digest = hashlib.sha256(fingerprint(engine, binary).encode())
    for path, blob in sorted(sources.items()):
        digest.update(path.encode() + b'\0' + hashlib.sha256(blob).digest())
    key = digest.hexdigest()
    entry = cache / (key + '.json')
    hit = False
    if entry.exists():
        try:
            raw = entry.read_bytes()
            checksum, payload = raw.split(b'\n', 1)
            hit = hashlib.sha256(payload).hexdigest().encode() == checksum
        except ValueError:
            hit = False
    if not hit:
        proc = subprocess.run(command(engine, binary), input=archive(sources), capture_output=True, timeout=600)
        if proc.returncode:
            info = re.search(rb'package errors: load=\d+ parse=\d+ type=\d+', proc.stderr)
            reason = info[0].decode() if info else 'check runtime, local modules and memory'
            raise RuntimeError(f'SSA failed ({proc.returncode}): {reason}')
        payload = proc.stdout
    data = json.loads(payload)
    for fn in data['Functions'] or []:
        if fn['Path'] not in sources:
            raise ValueError('graph file outside snapshot')
        fn['Path'] = root + fn['Path']
    if not hit:
        cache.mkdir(parents=True, exist_ok=True)
        with tempfile.NamedTemporaryFile(dir=cache, delete=False) as f:
            f.write(hashlib.sha256(payload).hexdigest().encode() + b'\n' + payload)
        os.replace(f.name, entry)
    data.update(engine=engine, cache_hit=hit, graph_key=key,
                graph_ms=round(1000 * (time.monotonic() - started)))
    return data

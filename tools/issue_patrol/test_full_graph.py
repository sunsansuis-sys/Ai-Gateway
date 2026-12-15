"""SSA cache and worktree indexing tests. No Docker or network required."""
import io
import json
from pathlib import Path
import tarfile
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import full_graph
import search_index
import semantic


class IndexTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)

    def test_per_blob_cache_updates_only_changed_files(self):
        index = search_index.SearchIndex({'a': b'debit', 'b': b'other', 'c': b'debit'}, self.root)
        self.assertEqual(index.search(b'debit'), {'a', 'c'})
        self.assertEqual(index.stats['scanned'], 2)
        changed = search_index.SearchIndex({'renamed': b'debit', 'b': b'new debit'}, self.root)
        self.assertEqual(changed.search(b'debit'), {'renamed', 'b'})
        self.assertEqual(changed.stats['reused'], 1)
        self.assertEqual(changed.stats['scanned'], 1)
        self.assertNotIn(b'debit', next(self.root.iterdir()).read_bytes())
        next(self.root.iterdir()).write_bytes(b'bad cache')
        refreshed = search_index.SearchIndex({'d': b'other'}, self.root)
        self.assertEqual(refreshed.search(b'debit'), set())
        self.assertEqual(refreshed.stats['scanned'], 1)

    def test_graph_reuse_and_invalidation(self):
        binary = self.root / 'tool'
        binary.write_bytes(b'v1')
        files = {'backend/go.mod': b'module x', 'backend/main.go': b'package main',
                 'backend/go.sum': b'abc', 'backend/ent/schema.go': b'package ent',
                 'backend/a_test.go': b'not included', 'frontend/page.vue': b'not included'}
        def run(*args, **kwargs):
            with tarfile.open(fileobj=io.BytesIO(kwargs['input'])) as tar:
                self.assertEqual(set(tar.getnames()), {'main.go', 'ent/schema.go', 'go.mod', 'go.sum'})
            return SimpleNamespace(returncode=0, stdout=b'{"Functions":[{"Path":"main.go"}]}')
        cache = self.root / 'cache'
        def analyze():
            return full_graph.analyze(files, 'backend/', 'docker', cache, binary)
        with patch.object(full_graph.subprocess, 'run', side_effect=run) as mock:
            self.assertFalse(analyze()['cache_hit'])
            files['frontend/page.vue'] = b'changed'
            self.assertTrue(analyze()['cache_hit'])
            self.assertEqual(analyze()['Functions'][0]['Path'], 'backend/main.go')
            next(cache.iterdir()).write_bytes(b'corruption')
            self.assertFalse(analyze()['cache_hit'])
            for path in ['backend/go.sum', 'backend/ent/schema.go', 'backend/main.go']:
                files[path] += b'\n'
                self.assertFalse(analyze()['cache_hit'])
            binary.write_bytes(b'v2')
            self.assertFalse(analyze()['cache_hit'])
            self.assertEqual(mock.call_count, 6)

    def test_isolated_failure_no_stderr_or_stale_cache(self):
        tool = self.root / 'tool'
        tool.write_bytes(b'v1')
        cache = self.root / 'cache'
        failed = SimpleNamespace(returncode=1, stderr=b'credential sample')
        with patch.object(full_graph.subprocess, 'run', return_value=failed):
            with self.assertRaises(RuntimeError) as caught:
                full_graph.analyze({}, '', 'docker', cache, tool)
        self.assertNotIn('credential', str(caught.exception))
        self.assertFalse(cache.exists())

    def test_full_inputs_and_candidate_labels(self):
        for p in ['backend/ent/schema.go', 'backend/cmd/server/wire_gen.go',
                  'backend/go.sum', 'backend/internal/pkg/openai/instructions.txt']:
            self.assertTrue(semantic.eligible(p, True))
            self.assertFalse(semantic.eligible(p))
        for p in ['backend/.env', 'backend/local.json', 'backend/vendor/pkg/a.go', '../bad.go']:
            self.assertFalse(semantic.eligible(p, True))
        data = dict(Functions=[dict(Path='f.go', Start=i, End=i, Name=f'f{i}') for i in range(1, 4)],
                    Edges=[dict(From=0, To=i, Line=1, Possible=True, Method=m)
                           for i, m in [(1, 'rta'), (2, 'cha')]])
        graph = semantic.GoGraph.__new__(semantic.GoGraph)
        graph.initialize({'f.go': b'one\ntwo\nthree'}, data, 1, False)
        context, _ = graph.context([dict(path='f.go', line=1)], str)
        self.assertEqual([x['resolution'] for x in context], ['declaration', 'rta_candidate', 'cha_candidate'])

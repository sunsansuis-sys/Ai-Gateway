"""Offline regression suite. Real Git fixtures, no remote services."""
from datetime import datetime
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

import feishu_delivery
import feishu_notify
import health
import llm_verify
import local_review
import patrol
import scheduled_run
import semantic
import test_patrol


class LocalReviewTest(unittest.TestCase):
    setUp = test_patrol.PatrolTest.setUp
    git = test_patrol.PatrolTest.git
    args = test_patrol.PatrolTest.args
    write_issues = test_patrol.PatrolTest.write_issues

    def prepare(self):
        (self.repo / 'go.mod').write_text('module example.test/demo\n')
        (self.repo / 'provider').mkdir()
        (self.repo / 'provider' / 'provider.go').write_text("""package provider
type Real struct{}
type Other struct{}
func (Real) Debit(n int) int { return n }
func (Other) Debit(n string) string { return n }
func Original() {}
""")
        (self.repo / 'route.go').write_text("""package billing
import "example.test/demo/provider"
type Account interface { Debit(int) int }
func RouteDirect(a provider.Real) { a.Debit(1) }
func RouteDynamic(a Account) { a.Debit(2) }
func Fake() { _ = "RouteDirect()" } // RouteDirect()
func Caller() { RouteDirect(provider.Real{}) }
""")
        (self.repo / '.gitignore').write_text('ignored.go\n')
        self.git('add', '.')
        self.git('commit', '-qm', 'base')
        (self.repo / 'route.go').write_text((self.repo / 'route.go').read_text().replace('RouteDirect', 'RouteDirty'))
        (self.repo / 'billing.go').unlink()
        (self.repo / 'new.go').write_text('package billing\nfunc NewHandler() { Caller() }\n')
        (self.repo / 'ignored.go').write_text('package billing\nfunc Ignored() {}\n')
        (self.repo / '.env').write_text('PRIVATE=fixture')
        self.issues.write_text(json.dumps([{'number': 1, 'title': 'RouteDirty NewHandler'},
                                          {'number': 2, 'title': 'RouteDynamic'}]))

    def test_freeze_filters_and_content_hash(self):
        self.prepare()
        snapshot = semantic.Worktree(self.repo, patrol.git)
        self.assertEqual(set(snapshot.files), {'go.mod', 'provider/provider.go', 'route.go', 'new.go'})
        self.assertEqual(snapshot.stats['untracked'], 1)
        self.assertEqual(snapshot.identity, semantic.Worktree(self.repo, patrol.git).identity)
        (self.repo / 'new.go').write_text('package billing\n')
        self.assertIn(b'NewHandler', snapshot.show(None, 'show', snapshot.identity + ':new.go'))
        self.assertNotEqual(snapshot.identity, semantic.Worktree(self.repo, patrol.git).identity)
        with patch('pathlib.Path.lstat', return_value=Mock(st_mode=0o120000)):
            self.assertIsNone(semantic.safe_read(self.repo, 'new.go'))

    @unittest.skipUnless(local_review.INDEX.is_file(), 'build the Go analyzer for integration tests')
    def test_pinned_and_dirty_graph_with_real_helper(self):
        self.prepare()
        self.write_issues_local('RouteDirect')
        args = self.args('fixed')
        args.go_index = local_review.INDEX
        manifest, _ = patrol.run(args)
        self.assertTrue(manifest['go_graph']['partial'])
        fixed = json.loads((self.root / 'fixed/findings.json').read_text(encoding='utf8'))[0]
        self.assertNotIn('RouteDirty', json.dumps(fixed))
        caller = [c for c in fixed['context'] if c['kind'] == 'caller']
        self.assertEqual([c['line'] for c in caller], [7])  # string/comment do not call
        self.assertTrue(any('Real).Debit' in c['symbol'] and c['resolution'] == 'typed' for c in fixed['context']))
        self.assertFalse(any('Other).Debit' in c['symbol'] for c in fixed['context']))
        self.issues.write_text(json.dumps([{'number': 1, 'title': 'RouteDirty NewHandler'},
                                          {'number': 2, 'title': 'RouteDynamic'}]))
        before = (self.root / 'state.json').read_bytes()
        out = self.root / 'local'
        with patch.object(patrol, 'fetch_issues', side_effect=AssertionError), \
             patch.object(llm_verify, 'make_chat', side_effect=AssertionError), \
             patch.object(feishu_notify, 'make_client', side_effect=AssertionError):
            local_review.run(self.repo, self.issues, out)
        self.assertEqual(before, (self.root / 'state.json').read_bytes())
        dirty, dynamic = json.loads((out / 'review_queue.json').read_text(encoding='utf8'))
        self.assertEqual({h['path'] for h in dirty['evidence']}, {'route.go', 'new.go'})
        candidates = [c for c in dynamic['context'] if c['resolution'] == 'interface_candidate']
        self.assertEqual(len(candidates), 1)
        self.assertIn('Real).Debit', candidates[0]['symbol'])
        with self.assertRaises(ValueError):
            feishu_delivery.load_bundles([out])
        with self.assertRaises(ValueError):
            feishu_notify.sync({}, {}, 1, [dirty], None, None, '')
        with self.assertRaises(ValueError):
            llm_verify.verify_issue(None, 'abc', dirty, None, None, None)

    def write_issues_local(self, title):
        self.issues.write_text(json.dumps([{'number': 1, 'title': title}]))

    def test_scheduled_fairness_and_scoped_queue(self):
        self.issues.write_text(json.dumps([{'number': n} for n in range(1, 8)]))
        def scan(name, limit=5):
            args = self.args(name)
            args.prefer_pending = True
            args.max_issues = limit
            args.no_context = True
            return patrol.run(args)
        self.assertEqual(scan('one')[1], 5)
        self.assertEqual(scan('two')[1], 2)
        self.assertEqual(scan('three')[1], 0)
        self.git('commit', '--allow-empty', '-qm', 'next')
        current = scan('new', 1)[0]
        queue = json.loads((self.root / 'new/review_queue.json').read_text(encoding='utf8'))
        self.assertEqual([q['commit'] for q in queue], [current['commit']])
        self.assertEqual(len(json.loads((self.root / 'two/review_queue.json').read_text(encoding='utf8'))), 7)

    def test_retry_rotation(self):
        self.issues.write_text(json.dumps([{'number': n} for n in (1, 2, 3)]))
        chosen = []
        with patch.object(llm_verify, 'llm_config', return_value=('url', 'model', 'fake')), \
             patch.object(llm_verify, 'make_chat', return_value=lambda messages: {}):
            for n in range(5):
                args = self.args('run' + str(n))
                args.verify = args.prefer_pending = args.no_context = True
                args.max_issues = 1
                patrol.run(args)
                chosen.append(json.loads((Path(args.output) / 'issues.json').read_text())[0]['number'])
        self.assertEqual(chosen, [1, 2, 3, 1, 2])


class GuardTest(unittest.TestCase):
    def test_paused_and_active_health(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            config = root / 'automation.toml'
            now = datetime(2026, 12, 13, 9, 30, tzinfo=health.CST)
            for status, stale in [('PAUSED', None), ('ACTIVE', True)]:
                config.write_text(f'status = "{status}"\nrrule = "FREQ=DAILY;BYHOUR=9;BYMINUTE=0;BYSECOND=0"')
                self.assertIs(health.inspect_run(root, config, now)['missing_recent_run'], stale)
            (root / 'scheduled.lock').touch()
            patrol.atomic_json(root / 'last-run.json', dict(output='runs/20261213T010001Z-run', status='failed'))
            result = health.inspect_run(root, config, now)
            self.assertFalse(result['missing_recent_run'])
            self.assertEqual(result['last_result'], 'failed')
            self.assertTrue(result['lock_present'])

    def test_offline_guards(self):
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(ValueError):
                scheduled_run.run(tmp, offline=True)
            with self.assertRaises(ValueError):
                scheduled_run.run(scheduled_run.REPO / 'output/issue-patrol/scheduled', 'fixture', True)
        self.assertNotIn('secretValue', patrol.redact('{"api_key": "secretValue with spaces"}'))
        self.assertNotIn('suffix', patrol.redact('sk-0123456789.part.suffix'))

    def test_negative_needs_citations_and_boolean_is_not_line_one(self):
        finding = dict(title='sample', body='', body_truncated=False, evidence_truncated=False,
                       evidence=[dict(path='x.go', line=1, snippet='guard')])
        for line, expected in [(None, 'unknown'), (True, 'unknown'), (1, 'refuted')]:
            claims = [] if line is None else [dict(path='x.go', line=line, claim='guard')]
            chat = Mock(side_effect=[dict(verdict='refuted', claims=claims), dict(final_verdict='refuted')])
            result = llm_verify.verify_issue(None, 'abc', finding, chat, lambda *args: b'guard', patrol.redact)
            self.assertEqual(result['final_verdict'], expected)

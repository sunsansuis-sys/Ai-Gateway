import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import scheduled_run as job


class ScheduledRunTests(unittest.TestCase):
    def test_existing_lock_is_preserved(self):
        with tempfile.TemporaryDirectory() as tmp:
            lock = Path(tmp) / 'scheduled.lock'
            lock.write_text('other run')
            with self.assertRaises(FileExistsError):
                job.run(tmp, 'fixture', True)
            self.assertEqual(lock.read_text(), 'other run')

    def test_exception_is_recorded_without_secret_and_unlocks(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(job.patrol, 'run', side_effect=ValueError('secret-token')):
            with self.assertRaises(ValueError):
                job.run(tmp, 'fixture', True)
            text = (Path(tmp) / 'last-run.json').read_text()
            self.assertNotIn('secret-token', text)
            self.assertEqual(json.loads(text)['status'], 'failed')
            self.assertFalse((Path(tmp) / 'scheduled.lock').exists())

    def test_model_and_delivery_failures_are_not_success(self):
        for model_status, delivery_errors in [('llm_failed', []), ('completed', [{'stage': 'message'}]), ('completed', [])]:
            with self.subTest(model_status=model_status, errors=delivery_errors), tempfile.TemporaryDirectory() as tmp:
                repo = Path(tmp) / 'repo'
                root = repo / 'output/job'
                def scan(args):
                    output = Path(args.output)
                    output.mkdir(parents=True)
                    (output / 'issues.json').write_text('[{"number": 1}]')
                    (output / 'review_queue.json').write_text(json.dumps([{'number': 1, 'llm': {'status': model_status}}]))
                    return {'commit': 'abc', 'issue_count': 1, 'llm_runs': 1}, 1
                with patch.object(job, 'REPO', repo), patch.object(job.feishu_delivery, 'load_config'), \
                     patch.object(job.os, 'environ', {**job.os.environ, 'ISSUE_PATROL_LLM_KEY': 'test-only', 'ISSUE_PATROL_LLM_MODEL': 'fake', 'ISSUE_PATROL_LLM_BASE_URL': 'https://example.invalid'}), \
                     patch.object(job.feishu_notify, 'config_from_env', return_value={}), \
                     patch.object(job.feishu_notify, 'make_client', return_value={'has_chat': True, 'target_fp': 'test', 'send_text': lambda text: 'msg', 'preflight': lambda: {}}), \
                     patch.object(job.feishu_notify, 'sync', return_value={'errors': delivery_errors}), \
                     patch.object(job.patrol, 'run', side_effect=scan):
                    result = job.run(root)
                expected = 'partial_failure' if model_status != 'completed' or delivery_errors else 'success'
                self.assertEqual(result['status'], expected)
                self.assertFalse((root / 'scheduled.lock').exists())
                self.assertFalse((repo / 'output/issue-patrol/feishu-delivery-state.json.lock').exists())


if __name__ == '__main__':
    unittest.main()

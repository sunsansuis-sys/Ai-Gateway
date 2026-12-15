import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

import failure_alert
import scheduled_run as job


class FailureAlertTests(unittest.TestCase):
    def test_dedup_recovery_recurrence_and_target_isolation(self):
        with tempfile.TemporaryDirectory() as tmp:
            send = Mock(return_value='msg')
            client = {'has_chat': True, 'target_fp': 'first', 'send_text': send}
            failure = {'status': 'failed', 'stage': 'scan_and_verify', 'error_type': 'TimeoutError'}
            first = failure_alert.notify(tmp, failure, client)
            self.assertEqual(first['status'], 'sent')
            self.assertEqual(failure_alert.notify(tmp, {**failure, 'output': 'another-run'}, client)['status'], 'deduped')
            self.assertEqual(send.call_count, 1)
            failure_alert.notify(tmp, failure, {**client, 'target_fp': 'second'})
            self.assertEqual(send.call_count, 2)
            failure_alert.notify(tmp, {'status': 'success'}, client)
            again = failure_alert.notify(tmp, failure, client)
            self.assertEqual(again['status'], 'sent')
            self.assertNotEqual(first['incident_id'], again['incident_id'])
            self.assertNotEqual(send.call_args_list[0].args[0], send.call_args_list[-1].args[0])

    def test_failed_or_unacknowledged_send_retries_same_incident_without_secrets(self):
        with tempfile.TemporaryDirectory() as tmp:
            send = Mock(side_effect=[RuntimeError('secret-token'), None, 'msg'])
            client = {'has_chat': True, 'target_fp': 'first', 'send_text': send}
            result = {'status': 'partial_failure', 'model_failures': [1],
                      'delivery': {'errors': [{'stage': 'row', 'error': 'secret-token'}]}}
            statuses = [failure_alert.notify(tmp, result, client)['status'] for _ in range(4)]
            self.assertEqual(statuses, ['failed', 'failed', 'sent', 'deduped'])
            self.assertEqual(send.call_count, 3)
            self.assertEqual(send.call_args_list[0], send.call_args_list[2])
            self.assertNotIn('secret-token', (Path(tmp) / 'alert-state.json').read_text(encoding='utf-8'))

    def test_distinct_failure_stage_alerts(self):
        with tempfile.TemporaryDirectory() as tmp:
            send = Mock(return_value='msg')
            client = {'has_chat': True, 'target_fp': 'first', 'send_text': send}
            for stage in ('row', 'message'):
                failure_alert.notify(tmp, {'status': 'partial_failure', 'delivery': {'errors': [{'stage': stage}]}}, client)
            self.assertEqual(send.call_count, 2)

    def test_preflight_failure_still_sends_and_preserves_original_exception(self):
        with tempfile.TemporaryDirectory() as tmp:
            send = Mock(return_value='msg')
            client = {'has_chat': True, 'target_fp': 'first', 'send_text': send,
                      'preflight': Mock(side_effect=RuntimeError('secret-token'))}
            with patch.object(job.feishu_delivery, 'load_config'), \
                 patch.object(job.os, 'environ', {**job.os.environ, 'ISSUE_PATROL_LLM_KEY': 'fake'}), \
                 patch.object(job.feishu_notify, 'config_from_env', return_value={}), \
                 patch.object(job.feishu_notify, 'make_client', return_value=client):
                with self.assertRaises(RuntimeError):
                    job.run(tmp)
            result = json.loads((Path(tmp) / 'last-run.json').read_text(encoding='utf-8'))
            self.assertEqual(result['stage'], 'feishu_preflight')
            self.assertEqual(result['alert']['status'], 'sent')
            self.assertEqual(len(list((Path(tmp) / 'executions').glob('*.json'))), 1)
            self.assertFalse((Path(tmp) / 'scheduled.lock').exists())
            self.assertNotIn('secret-token', send.call_args.args[0])

    def test_no_transport_is_recorded_without_attempt(self):
        self.assertEqual(failure_alert.notify('unused', {'status': 'failed'}, None), {'status': 'unavailable'})


if __name__ == '__main__':
    unittest.main()

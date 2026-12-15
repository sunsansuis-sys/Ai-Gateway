import io
import json
import tempfile
from pathlib import Path
import unittest
from unittest.mock import patch

import feishu_notify as feishu
import feishu_delivery as delivery


class FeishuDeliveryTest(unittest.TestCase):
    def test_numeric_strings_read_back_and_match_issue_without_duplicate_create(self):
        feishu.validate_readback({'fields': {'引文数': '0', '上下文数': '12'}}, {'引文数': 0, '上下文数': 12})
        for value in ('7371', '7371.0', 7371, 7371.0):
            self.assertTrue(feishu.field_equals(value, 7371))
        for value in ('7371.1', 'NaN', '', None, True):
            self.assertFalse(feishu.field_equals(value, 7371))
        self.assertFalse(feishu.field_equals('false', False))

    def test_schema_rejects_text_for_numeric_counts_before_writing(self):
        fields = [{'field_name': k, 'type': v} for k, v in feishu.FIELD_TYPES.items()]
        feishu.validate_fields(fields)
        next(f for f in fields if f['field_name'] == '引文数')['type'] = 1
        with self.assertRaisesRegex(ValueError, '引文数'):
            feishu.validate_fields(fields)

    def test_readback_accepts_rich_text_and_rejects_wrong_machine_values(self):
        record = {'fields': {'标题': [{'text': 'hello'}], 'Issue': 5.0, '支付强制': True, '备注': 'human'}}
        feishu.validate_readback(record, {'标题': 'hello', 'Issue': 5, '支付强制': True})
        with self.assertRaisesRegex(RuntimeError, '支付强制'):
            feishu.validate_readback(record, {'支付强制': False})

    def test_real_client_token_refresh_and_message_acknowledgement(self):
        responses = [{'code': 0, 'tenant_access_token': 'first'}, {'code': 99991663},
                     {'code': 0, 'tenant_access_token': 'second'}, {'code': 0, 'data': {'message_id': 'om_test'}}]
        requests = []
        class Opener:
            def open(self, request, timeout):
                requests.append(request)
                return io.BytesIO(json.dumps(responses.pop(0)).encode())
        config = {'app_id': 'cli_test', 'app_secret': 'private', 'app_token': 'base_test',
                  'table_id': 'tbl_test', 'chat_id': 'oc_test'}
        with patch('urllib.request.build_opener', return_value=Opener()):
            client = feishu.make_client(config)
            self.assertEqual(client['send_text']('test'), 'om_test')
        sends = [json.loads(r.data) for r in requests if '/im/v1/messages' in r.full_url]
        self.assertEqual(sends[0]['uuid'], sends[1]['uuid'])
        self.assertEqual(requests[-1].get_header('Authorization'), 'Bearer second')

    def test_missing_message_id_not_recorded_as_success(self):
        responses = [{'code': 0, 'tenant_access_token': 't'}, {'code': 0, 'data': {}}]
        class Opener:
            def open(self, request, timeout):
                return io.BytesIO(json.dumps(responses.pop(0)).encode())
        with patch('urllib.request.build_opener', return_value=Opener()):
            client = feishu.make_client({'app_id': 'a', 'app_secret': 's', 'app_token': 'b',
                                         'table_id': 't', 'chat_id': 'c'})
            with self.assertRaisesRegex(RuntimeError, 'message_id'):
                client['send_text']('test')

    def test_bundle_overlay_keeps_latest_issue_and_rejects_mixed_commits(self):
        with tempfile.TemporaryDirectory() as tmp:
            paths = [Path(tmp)/'old', Path(tmp)/'new']
            for i, p in enumerate(paths):
                p.mkdir()
                (p/'manifest.json').write_text(json.dumps({'source': 'owner/repo'}))
                (p/'review_queue.json').write_text(json.dumps([{'source': 'owner/repo', 'number': 1,
                                                              'commit': 'abc', 'title': str(i)}]))
            _, queue = delivery.load_bundles(paths)
            self.assertEqual(queue[0]['title'], '1')
            (paths[1]/'review_queue.json').write_text(json.dumps([{'source': 'owner/repo', 'number': 2, 'commit': 'def'}]))
            with self.assertRaisesRegex(ValueError, 'one fixed commit'):
                delivery.load_bundles(paths)

    def test_readback_failure_keeps_row_retryable_and_preserves_human_fields(self):
        item = {'source': 'owner/repo', 'number': 1, 'title': 'test', 'commit': 'abc',
                'review_status': 'needs_manual_review'}
        manifest = {'source': 'owner/repo', 'commit': 'abc', 'created_at': 'today'}
        writes = []
        client = {'target_fp': 't', 'has_chat': False, 'find_record': lambda *a: 'record',
                  'update_record': lambda record, fields: writes.append(fields),
                  'get_record': lambda record: {'fields': {}}}
        state = {}
        result = feishu.sync(state, manifest, 1, [item], client, lambda s: s, 'out')
        self.assertTrue(result['errors'])
        self.assertEqual(state['notify']['targets']['t']['rows'], {})
        self.assertNotIn('复核状态', writes[0])
        self.assertNotIn('备注', writes[0])


if __name__ == '__main__':
    unittest.main()

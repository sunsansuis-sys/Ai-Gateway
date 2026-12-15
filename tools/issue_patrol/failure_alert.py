"""Persist incident identities before sending; only acknowledged alerts are deduped."""
from datetime import datetime, timezone
import hashlib
import json
from pathlib import Path
import uuid

import patrol


def notify(root, result, client):
    # Caller holds scheduled.lock for the entire run, including this checkpoint.
    if not client or not client.get('has_chat'):
        return {'status': 'unavailable'}
    path = Path(root) / 'alert-state.json'
    state = json.loads(path.read_text(encoding='utf-8')) if path.exists() else {'version': 1, 'targets': {}}
    if state.get('version') != 1:
        raise ValueError('unsupported alert state')
    target = state['targets'].setdefault(client['target_fp'], {'active': {}})
    if result['status'] == 'success':
        target['active'] = {}
        patrol.atomic_json(path, state)
        return {'status': 'healthy'}
    signature = {
        'stage': result.get('stage', 'unknown'),
        'error_type': result.get('error_type', ''),
        'model_failed': bool(result.get('model_failures')),
        'delivery_stages': sorted({x.get('stage', 'unknown') for x in result.get('delivery', {}).get('errors', [])}),
    }
    key = hashlib.sha256(json.dumps(signature, sort_keys=True).encode()).hexdigest()[:24]
    now = datetime.now(timezone.utc).isoformat()
    incident = target['active'].get(key)
    if not incident:
        incident = {'id': uuid.uuid4().hex, 'first_seen': now, 'attempts': 0}
        # Stable text across retries also preserves the client's message UUID.
        incident['text'] = (
            '【Issue 巡检失败告警】\n'
            f'阶段：{signature["stage"]}；异常类型：{signature["error_type"] or "无"}\n'
            f'模型失败：{"是" if signature["model_failed"] else "否"}；'
            f'投递失败环节：{",".join(signature["delivery_stages"]) or "无"}\n'
            f'首次发生（UTC）：{now}\n'
            '请检查本机 output/issue-patrol/scheduled/last-run.json 和运行记录。'
            '下次定时运行会重新检查；本通知不代表自动修复。\n'
            f'事件编号：{incident["id"]}'
        )
        target['active'][key] = incident
    incident['last_seen'] = now
    if incident.get('message_id'):
        patrol.atomic_json(path, state)
        return {'status': 'deduped', 'incident_id': incident['id'], 'message_id': incident['message_id']}
    incident['attempts'] += 1
    patrol.atomic_json(path, state)
    try:
        message_id = client['send_text'](incident['text'])
        if not isinstance(message_id, str) or not message_id:
            raise ValueError('missing message acknowledgement')
        incident['message_id'] = message_id
        incident.pop('error_type', None)
        status = 'sent'
    except Exception as exc:
        # Do not include response bodies, issue text, keys or exception messages.
        incident['error_type'] = type(exc).__name__
        status = 'failed'
    patrol.atomic_json(path, state)
    return {'status': status, 'incident_id': incident['id'],
            'message_id': incident.get('message_id'), 'attempts': incident['attempts']}

"""One bounded patrol run; scheduling is managed by the Codex chat automation."""
import argparse
from datetime import datetime, timezone
import json
import os
from pathlib import Path
from types import SimpleNamespace
import uuid

import patrol
import feishu_delivery
import feishu_notify
import llm_verify
import failure_alert

REPO = Path(__file__).resolve().parents[2]


def run(root, issues=None, offline=False, go_index=None):
    root = Path(root).resolve()
    if offline and (not issues or root.is_relative_to((REPO / 'output/issue-patrol/scheduled').resolve())):
        raise ValueError('offline mode needs a snapshot and an isolated directory')
    root.mkdir(parents=True, exist_ok=True)
    lock = root / 'scheduled.lock'
    fd = os.open(lock, os.O_CREAT | os.O_EXCL | os.O_WRONLY)
    os.close(fd)
    result = {'status': 'failed'}
    client = None
    stage = 'configuration'
    output = root / 'runs' / (datetime.now(timezone.utc).strftime('%Y%m%dT%H%M%SZ-') + uuid.uuid4().hex[:8])
    try:
        if not offline:
            feishu_delivery.load_config(REPO / 'tools/issue_patrol/feishu.env.local')
            # Build the alert transport before model checks; it does not require table preflight.
            client = feishu_notify.make_client(feishu_notify.config_from_env())
            os.environ.setdefault('ISSUE_PATROL_LLM_BASE_URL', os.environ.get('DEEPSEEK_API_BASE', 'https://api.deepseek.com/v1'))
            os.environ.setdefault('ISSUE_PATROL_LLM_MODEL', 'deepseek-flash')
            os.environ.setdefault('ISSUE_PATROL_LLM_KEY', os.environ.get('DEEPSEEK_API_KEY', ''))
            if not os.environ['ISSUE_PATROL_LLM_KEY']:
                raise ValueError('Missing model key in process environment')
            llm_verify.llm_config()
            if not client.get('has_chat', True):
                raise ValueError('Missing Feishu chat configuration')
            stage = 'feishu_preflight'
            client['preflight']()
        args = SimpleNamespace(repo=str(REPO), source='Wei-Shaw/sub2api', revision='HEAD',
            issues=issues, max_pages=1, max_issues=5, issue_state='open',
            state_file=str(root / 'scan-state.json'), output=str(output), verify=not offline,
            reverify=False, no_context=False, notify=False, prefer_pending=True, go_index=go_index)
        stage = 'scan_and_verify'
        manifest, count = patrol.run(args)
        queue = json.loads((output / 'review_queue.json').read_text(encoding='utf-8'))
        current = {x['number'] for x in json.loads((output / 'issues.json').read_text(encoding='utf-8'))}
        failures = [x['number'] for x in queue if x['number'] in current
                    and not offline and x.get('llm', {}).get('status') != 'completed']
        delivery = {'errors': [], 'message': 'offline'}
        if not offline:
            stage = 'feishu_delivery'
            # Share the already validated delivery checkpoint, including human-column protection.
            state_path = REPO / 'output/issue-patrol/feishu-delivery-state.json'
            state_path.parent.mkdir(parents=True, exist_ok=True)
            delivery_lock = state_path.with_name(state_path.name + '.lock')
            fd = os.open(delivery_lock, os.O_CREAT | os.O_EXCL | os.O_WRONLY)
            os.close(fd)
            try:
                state = json.loads(state_path.read_text(encoding='utf-8')) if state_path.exists() else {}
                delivery = feishu_notify.sync(state, manifest, count, queue, client, patrol.redact, output.name)
                patrol.atomic_json(state_path, state)
                patrol.atomic_json(output / 'notify.json', delivery)
            finally:
                delivery_lock.unlink()
        result = {'status': 'partial_failure' if failures or delivery['errors'] else 'success',
                  'output': str(output), 'commit': manifest['commit'], 'issues': manifest['issue_count'],
                  'llm_runs': manifest['llm_runs'], 'model_failures': failures,
                  'delivery': delivery, 'offline': offline}
        result['stage'] = 'verification_or_delivery' if failures or delivery['errors'] else 'complete'
        return result
    except Exception as exc:
        # Never persist arbitrary exception payloads, which may contain credentials.
        result = {'status': 'failed', 'stage': stage, 'error_type': type(exc).__name__, 'output': str(output)}
        raise
    finally:
        try:
            if not offline:
                try:
                    result['alert'] = failure_alert.notify(root, result, client)
                except Exception as exc:
                    result['alert'] = {'status': 'failed', 'error_type': type(exc).__name__}
                if result['status'] == 'success' and result['alert']['status'] in ('failed', 'unavailable'):
                    result['status'] = 'partial_failure'
            # Keep an immutable per-run result even if scanning failed before its bundle existed.
            (root / 'executions').mkdir(parents=True, exist_ok=True)
            patrol.atomic_json(root / 'executions' / (output.name + '.json'), result)
            patrol.atomic_json(root / 'last-run.json', result)
        finally:
            lock.unlink()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--root')
    parser.add_argument('--go-index', help='trusted local Go index executable')
    parser.add_argument('--issues', help='optional offline issue snapshot')
    parser.add_argument('--offline', action='store_true', help='no model or Feishu calls; requires --issues')
    args = parser.parse_args()
    if args.offline and not args.issues:
        parser.error('--offline requires --issues')
    try:
        default = 'scheduled-offline' if args.offline else 'scheduled'
        result = run(args.root or REPO / 'output/issue-patrol' / default, args.issues, args.offline, args.go_index)
        print(json.dumps(result, ensure_ascii=False))
        return 0 if result['status'] == 'success' else 2
    except Exception as exc:
        print(json.dumps({'status': 'failed', 'error_type': type(exc).__name__}))
        return 1


if __name__ == '__main__':
    raise SystemExit(main())

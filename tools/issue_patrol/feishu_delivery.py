"""Deliver existing review bundles without rescanning code or calling a model.

Default is a local preview. --check checks remote schema/group; --send performs
explicit writes, checks row readback and persists dedup progress. No shell sourcing.
"""
import argparse
from datetime import datetime, timezone
import json
import os
from pathlib import Path

import feishu_notify
import patrol

CONFIG_KEYS = ('FEISHU_APP_ID', 'FEISHU_APP_SECRET', 'FEISHU_BITABLE_APP_TOKEN',
               'FEISHU_BITABLE_TABLE_ID', 'FEISHU_CHAT_ID')


def load_config(path):
    if not path:
        return
    for line in Path(path).read_text(encoding='utf-8-sig').splitlines():
        if not line.strip() or line.lstrip().startswith('#'):
            continue
        key, sep, value = line.partition('=')
        key = key.strip()
        if not sep or key not in CONFIG_KEYS:
            raise ValueError('invalid config entry; use the supplied template')
        os.environ[key] = value.strip().strip('\"\'')


def load_bundles(paths):
    merged, origin, hashes = {}, None, set()
    for directory in paths:
        directory = Path(directory)
        manifest = json.loads((directory / 'manifest.json').read_text(encoding='utf-8'))
        queue = json.loads((directory / 'review_queue.json').read_text(encoding='utf-8'))
        feishu_notify.require_deliverable(manifest, queue)
        if origin and origin != manifest['source']:
            raise ValueError('delivery bundles must have the same source repository')
        origin = manifest['source']
        for item in queue:
            if item['source'] != origin or not item.get('commit'):
                raise ValueError('review item source/commit is missing or mismatched')
            merged[(item['source'], item['number'])] = item
    queue = list(merged.values())
    hashes = {item['commit'] for item in queue}
    if len(hashes) != 1:
        raise ValueError('select nonempty bundles from one fixed commit for this delivery')
    manifest = {'source': origin, 'commit': hashes.pop(), 'created_at': datetime.now(timezone.utc).isoformat(),
                'delivery_only': True}
    return manifest, queue


def run(args):
    output = Path(args.output)
    if output.exists():
        raise FileExistsError('output already exists; choose a new output directory')
    manifest, queue = load_bundles(args.bundle)
    # Only these machine fields leave the machine, never code or issue bodies.
    preview = {'manifest': manifest, 'rows': [feishu_notify.create_fields(x, x['commit'], manifest['created_at']) for x in queue],
               'message': feishu_notify.build_message(manifest, len(queue), queue, '已核验快照')}
    if not args.send and not args.check:
        output.mkdir(parents=True)
        patrol.atomic_json(output / 'preview.json', preview)
        return {'mode': 'preview', 'rows': len(queue), 'external_calls': 0}
    load_config(args.config)
    config = feishu_notify.config_from_env()
    if not config['chat_id']:
        raise ValueError('group delivery requires FEISHU_CHAT_ID')
    client = feishu_notify.make_client(config)
    preflight = client['preflight']()
    output.mkdir(parents=True)
    patrol.atomic_json(output / 'preflight.json', preflight)
    patrol.atomic_json(output / 'preview.json', preview)
    if args.check:
        return {'mode': 'check', **preflight}
    state_path = Path(args.state_file)
    state_path.parent.mkdir(parents=True, exist_ok=True)
    lock = state_path.with_name(state_path.name + '.lock')
    descriptor = os.open(lock, os.O_CREAT | os.O_EXCL | os.O_WRONLY)
    os.close(descriptor)
    try:
        state = json.loads(state_path.read_text(encoding='utf-8')) if state_path.exists() else {}
        result = feishu_notify.sync(state, manifest, len(queue), queue, client, patrol.redact, '已核验快照')
        patrol.atomic_json(state_path, state)
        patrol.atomic_json(output / 'notify.json', result)
        return {'mode': 'send', **result}
    finally:
        lock.unlink()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--bundle', action='append', required=True, help='repeat; later bundle replaces duplicate items')
    parser.add_argument('--output', required=True)
    parser.add_argument('--config', help='local KEY=VALUE file (never executed)')
    parser.add_argument('--state-file', default='output/issue-patrol/feishu-delivery-state.json')
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--check', action='store_true')
    mode.add_argument('--send', action='store_true')
    args = parser.parse_args()
    try:
        result = run(args)
        print(json.dumps(result, ensure_ascii=False))
        return 2 if result.get('errors') else 0
    except (ValueError, OSError, RuntimeError, KeyError) as exc:
        # Configuration may contain credentials: never echo source line or arbitrary payloads.
        print('Feishu delivery failed: ' + patrol.redact(str(exc))[:500])
        return 1


if __name__ == '__main__':
    raise SystemExit(main())

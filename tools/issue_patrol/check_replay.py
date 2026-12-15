"""Regression checks for the five local 2026-12-11 Issues. No model verdicts."""
import argparse
import json
from pathlib import Path

FAILOVER = ('shouldFailoverUpstreamError', 'handleFailoverSideEffects')
EXPECTED = {
    9365: ('configuredServiceTierMultiplier', 'computeTokenBreakdown'),
    9347: FAILOVER,
    9355: ('CheckBalanceAfterDeduction', 'crossedDownward'),
    9363: FAILOVER,
    9362: ('SyncUpstreamModelsPreview', 'SyncUpstreamModelCatalog'),
}


def check(directory):
    manifest = json.loads((directory / 'manifest.json').read_text(encoding='utf8'))
    queue = json.loads((directory / 'review_queue.json').read_text(encoding='utf8'))
    by_id = {x['number']: x for x in queue}
    errors = []
    if manifest['llm_verified'] or manifest['notify_enabled'] or manifest['input_mode'] not in ('offline', 'worktree'):
        errors.append('not an offline scan')
    for number, symbols in EXPECTED.items():
        finding = by_id.get(number, {})
        context = finding.get('context', [])
        names = {c.get('symbol', '').rsplit('.', 1)[-1] for c in context
                 if c.get('resolution') in ('typed', 'declaration')}
        if not set(symbols) <= names:
            errors.append(f'#{number} missing {sorted(set(symbols) - names)}')
        if finding.get('commit') != manifest['commit'] or finding.get('llm'):
            errors.append(f'#{number} wrong scope')
        if number in (9355, 9365) and finding.get('review_status') != 'mandatory_payment_review':
            errors.append(f'#{number} missing mandatory payment review')
    return errors


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('bundles', type=Path, nargs='+')
    failures = []
    for path in parser.parse_args().bundles:
        errors = check(path)
        print(json.dumps(dict(bundle=path.name, cases=len(EXPECTED), errors=errors)))
        failures.extend(errors)
    raise SystemExit(bool(failures))

"""Read a local Issue export and a frozen worktree. No verification or delivery."""
import argparse
from datetime import datetime, timezone
import json
from pathlib import Path
import os

import evidence_windows
import patrol
import semantic
import full_graph

ROOT = Path(__file__).resolve().parents[2]
INDEX = ROOT / 'output/issue-patrol/bin' / ('goindex.exe' if os.name == 'nt' else 'goindex')


def run(repo, issues, output, go_index=INDEX, limit=20):
    repo, output = Path(repo).resolve(), Path(output).resolve()
    if output.exists():
        raise FileExistsError('choose a fresh evidence directory')
    if output.is_relative_to(ROOT / 'output/issue-patrol/scheduled'):
        raise ValueError('use a separate local output')
    raw = json.loads(Path(issues).read_text(encoding='utf-8-sig'))
    if not isinstance(raw, list):
        raise ValueError('expected a local GitHub issue array')
    items = patrol.normalize_issues(raw)
    full = str(go_index) in ('docker', 'native')
    snapshot = semantic.Worktree(repo, patrol.git, full=full)
    graph = semantic.GoGraph(snapshot.files, go_index)
    rev = snapshot.identity
    findings = []
    for item in items[:limit]:
        terms = patrol.search_terms(item)
        evidence, truncated = patrol.collect_evidence(repo, rev, terms, snapshot)
        context, clipped = graph.context(evidence, patrol.redact)
        windows = evidence_windows.collect(repo, rev, evidence, context, item['title'] + '\n' + item['body'],
                                           snapshot.show, patrol.redact)
        findings.append(dict(item, local_only=True, commit=rev, source='Wei-Shaw/sub2api', terms=terms,
                             evidence=evidence, evidence_truncated=truncated, context=context,
                             context_truncated=clipped, code_windows=windows,
                             review_status='mandatory_payment_review' if item['mandatory_payment_review']
                             else 'needs_manual_review'))
    manifest = dict(local_only=True, source='Wei-Shaw/sub2api', commit=rev, input_mode='worktree',
                    created_at=datetime.now(timezone.utc).isoformat(), snapshot=snapshot.stats,
                    graph_mode=full_graph.VERSION if full else semantic.VERSION, go_graph=graph.stats, llm_verified=False, notify_enabled=False,
                    issue_count=len(findings), unchanged_count=0, available_issue_count=len(items),
                    issue_limit_truncated=len(items) > limit, fetch_truncated=None)
    output.mkdir(parents=True)
    for name, data in [('manifest', manifest), ('findings', findings), ('review_queue', findings)]:
        patrol.atomic_json(output / (name + '.json'), data)
    (output / 'report.md').write_text(patrol.render_report(manifest, findings), encoding='utf-8')
    return manifest


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument('--repo', type=Path, default=ROOT)
    parser.add_argument('--go-index', default=INDEX, help='docker, native or a legacy goindex executable')
    parser.add_argument('--issues', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--max-issues', type=int, choices=range(1, 501), default=20)
    args = parser.parse_args()
    print(json.dumps(run(args.repo, args.issues, args.output, args.go_index, args.max_issues)))

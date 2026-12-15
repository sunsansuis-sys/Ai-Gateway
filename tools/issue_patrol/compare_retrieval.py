"""Paired retrieval-only regression on the five 2026-12-11 reports.

Each pair shares exact fixed-commit Git hits. Count a target if a displayed
source line is inside that function, not just a mention or a speculative edge.
The static function ranges are the same scoring oracle for both arms.
"""
import argparse
import json
from pathlib import Path
import time

import check_replay
import patrol
import semantic


def covered(graph, lines, expected):
    found = set()
    for line in lines:
        if line.get('resolution', '').endswith('_candidate'):
            continue
        for i in graph.by_path.get(line['path'], []):
            f = graph.functions[i]
            if f['Start'] <= line['line'] <= f['End']:
                name = f['Name'].rsplit('.', 1)[-1]
                if name in expected:
                    found.add(name)
                break
    return sorted(found)


def same_budget(graph, hits):
    """Keep half of the ranked Git entries and use the rest for unique graph lines."""
    split = (len(hits) + 1) // 2
    direct = hits[:split]
    extra, _ = graph.context(direct, patrol.redact)
    selected = {}
    for line in direct + extra + hits[split:]:
        if len(selected) == len(hits):
            break
        selected.setdefault((line['path'], line['line']), line)
    return list(selected.values())


def compare(repo, revision, issues, engine):
    sha = patrol.git(repo, 'rev-parse', '--verify', '--end-of-options', revision + '^{commit}').decode().strip()
    items = patrol.normalize_issues(json.loads(issues.read_text(encoding='utf-8-sig')))
    by_id = {i['number']: i for i in items}
    if not set(check_replay.EXPECTED) <= by_id.keys():
        raise ValueError('requires the five 2026-12-11 reports')
    files = dict(semantic.pinned_files(repo, sha, patrol.git, full=True))
    graph = semantic.GoGraph(files, engine)
    rows = []
    for number, goals in check_replay.EXPECTED.items():
        terms = patrol.search_terms(by_id[number])
        t0 = time.monotonic()
        hits, _ = patrol.collect_evidence(repo, sha, terms)
        t1 = time.monotonic()
        context, truncated = graph.context(hits, patrol.redact)
        t2 = time.monotonic()
        baseline = covered(graph, hits, goals)
        augmented = covered(graph, hits + context, goals)
        bounded = same_budget(graph, hits)
        rows.append(dict(issue=number, expected=goals, git=baseline, git_ssa=augmented,
                         equal_budget=covered(graph, bounded, goals), equal_lines=len(bounded),
                         hit_lines=len(hits), context_entries=len(context), truncated=truncated,
                         git_ms=round((t1-t0)*1000, 2), expand_ms=round((t2-t1)*1000, 2)))
    def summarize(field):
        return dict(covered=sum(len(r[field]) for r in rows),
                    both=sum(len(r[field]) == len(r['expected']) for r in rows))
    return dict(commit=sha, graph=graph.stats['graph_key'], targets=sum(len(r['expected']) for r in rows),
                git=summarize('git'), git_ssa=summarize('git_ssa'), equal_budget=summarize('equal_budget'), rows=rows)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--repo', type=Path, default=Path(__file__).resolve().parents[2])
    parser.add_argument('--issues', type=Path, required=True)
    parser.add_argument('--revision', default='HEAD')
    parser.add_argument('--engine', choices=['docker', 'native'], default='docker')
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    if args.output.exists():
        parser.error('use a new output file')
    result = compare(args.repo, args.revision, args.issues, args.engine)
    with args.output.open('x', encoding='utf-8') as f:
        json.dump(result, f, ensure_ascii=False, indent=2)
        f.write('\n')
    print(json.dumps(result))

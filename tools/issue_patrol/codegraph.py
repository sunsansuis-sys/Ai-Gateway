"""Text-level call context for retrieval hits: enclosing function, callers, callees.

Read-only git queries against the pinned commit; Python standard library only.
This is NOT a semantic call graph: interface implementations, dynamic dispatch and
cross-file type resolution are not resolved. Callers include test files. Entries
capped (MAX_*) and marked truncated; all snippets pass the caller-supplied redact.
"""
from __future__ import annotations

import re
import evidence_windows

ENCLOSING_GO = re.compile(r"^\s*func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)\s*[\(\[]")
TS_FUNC = re.compile(r"^\s*(?:export\s+)?(?:async\s+)?function\s+([A-Za-z_]\w*)\s*\("
                     r"|^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_]\w*)\s*=\s*(?:async\s*)?(?:function|\([^)]*\)\s*=>|[A-Za-z_]\w*\s*=>)")
CALLEE_CALL = re.compile(r"\b([A-Za-z_]\w{2,60})\s*\(")
KEYWORDS = set("if for while switch catch return func function await async new delete typeof instanceof "
               "do else try finally case default super this self range go defer".split())
MAX_ENCLOSED_PER_FINDING = 6
MAX_CONTEXT_PER_FINDING = 12
MAX_CALLERS_PER_NAME = 5
INDEX_PATTERN = r"^func (\([^)]*\) )?[A-Za-z_]"


def _func_name(pattern, line):
    m = pattern.match(line)
    if not m:
        return None
    for group in m.groups():
        if group and group not in KEYWORDS:
            return group
    return None


def func_symbol_index(git_fn, repo, commit: str) -> dict:
    """One git grep over the pinned commit: Go top-level func name -> first definition sites."""
    out = {}
    try:
        raw = git_fn(repo, "grep", "-n", "-I", "-E", INDEX_PATTERN, commit, "--", "*.go",
                     ":(exclude)backend/ent/**", ":(exclude)**/wire_gen.go", ":(exclude)**/vendor/**",
                     allow_empty=True).decode("utf-8", "replace")
    except RuntimeError:
        return out
    for line in raw.splitlines():
        if not line.startswith(commit + ":"):
            continue
        rest = line[len(commit) + 1:]
        path, _, tail = rest.partition(":")
        number_text, _, content = tail.partition(":")
        name = _func_name(ENCLOSING_GO, content)
        if not name or not number_text.isdigit():
            continue
        entry = out.setdefault(name, [])
        if len(entry) < 3:
            entry.append({"path": path, "line": int(number_text), "snippet": content.strip()[:240]})
    return out


def enclosing(lines: list[str], line: int, path: str):
    if path.endswith('.go'):
        fn = evidence_windows.locate(lines, evidence_windows.go_functions(lines), line)
        return (fn[0], fn[1]) if fn else (None, None)
    pattern = ENCLOSING_GO if path.endswith(".go") else TS_FUNC
    for number in range(min(line, len(lines)), 0, -1):
        name = _func_name(pattern, lines[number - 1])
        if name:
            return name, number
    return None, None


def function_body(lines: list[str], header_line: int, path: str):
    start = header_line - 1
    if path.endswith(".go"):
        for _, header, end in evidence_windows.go_functions(lines):
            if header == header_line:
                return lines[start:end]
        return []
    return lines[start:start + 200]


def callees_of(body: list[str], symbols: dict, enclosing_name: str):
    counts = {}
    for line in body[1:]:
        if line.lstrip().startswith("//"):
            continue
        for name in CALLEE_CALL.findall(line):
            if name in symbols and name != enclosing_name and name not in KEYWORDS:
                counts[name] = counts.get(name, 0) + 1
    ranked = sorted(counts, key=lambda n: (-counts[n], n))[:MAX_CONTEXT_PER_FINDING]
    entries = []
    for name in ranked:
        site = symbols.get(name, [None])[0]
        if site:
            entries.append({"path": site["path"], "line": site["line"], "snippet": site["snippet"],
                            "kind": "callee", "relates_to": name})
    return entries


def callers_of(git_fn, repo, commit: str, symbols: dict, name: str, body_paths=()):
    """git grep 'name(' at the pinned commit; definition and comment lines excluded."""
    if name not in symbols:
        return [], False
    hits = []
    args = ["grep", "-n", "-I", "-F", "-e", name + "(", commit, "--", "*.go", "*.ts", "*.vue", "*.py",
            ":(exclude)backend/ent/**", ":(exclude)**/vendor/**", ":(exclude)**/node_modules/**"]
    try:
        raw = git_fn(repo, *args, allow_empty=True).decode("utf-8", "replace")
    except RuntimeError:
        return hits, False
    for line in raw.splitlines():
        if not line.startswith(commit + ":"):
            continue
        rest = line[len(commit) + 1:]
        path, _, tail = rest.partition(":")
        number_text, _, content = tail.partition(":")
        if not number_text.isdigit() or (path, int(number_text)) in body_paths:
            continue
        stripped = content.strip()
        if stripped.startswith("//") or _func_name(ENCLOSING_GO, content) == name or _func_name(TS_FUNC, content) == name:
            continue
        hits.append({"path": path, "line": int(number_text), "snippet": stripped[:240],
                     "kind": "caller", "relates_to": name})
        if len(hits) >= MAX_CALLERS_PER_NAME:
            return hits, True
    return hits, False


def enrich(repo, commit: str, evidence: list, git_fn, show, redact, symbols: dict) -> tuple[list, bool]:
    """Build bounded call context for retrieval hits (deduped, capped, redacted)."""
    context, seen, truncated = [], set(), False
    files = {}
    enclosed = []
    for hit in evidence:
        key = (hit["path"], hit["line"])
        if key in seen:
            continue
        seen.add(key)
        if hit["path"] not in files:
            try:
                files[hit["path"]] = show(repo, "show", commit + ":" + hit["path"]).decode("utf-8", "replace").splitlines()
            except Exception:
                files[hit["path"]] = []
        name, header = enclosing(files[hit["path"]], hit["line"], hit["path"])
        if not name:
            continue
        enclosed.append((name, header, hit["path"]))
    # Deduplicate enclosing names BEFORE applying the cap, so a definition-site hit
    # (whose callers are the interesting context) is not squeezed out by repeated call sites.
    names, seen_names = [], set()
    for name, header, path in enclosed:
        if name in KEYWORDS or name in seen_names:
            continue
        seen_names.add(name)
        names.append((name, header, path))
    if len(names) > MAX_ENCLOSED_PER_FINDING:
        truncated = True
    names = names[:MAX_ENCLOSED_PER_FINDING]
    body_lines = {}
    for name, header, path in names:
        entry = {"path": path, "line": header, "snippet": redact(files[path][header - 1].strip()[:240]),
                 "kind": "enclosing", "relates_to": name}
        context.append(entry)
        body = function_body(files[path], header, path)
        body_lines[(path, name)] = body
        for call in callees_of(body, symbols, name):
            call["snippet"] = redact(call["snippet"])
            context.append(call)
    caller_items = []
    for name, header, path in names:
        sites = {(path, header)}
        more, capped = callers_of(git_fn, repo, commit, symbols, name, body_paths=sites)
        caller_items.extend(more)
        truncated |= capped
    context.extend(caller_items)
    # Deduplicate, stable order, global cap.
    unique, seen_keys, dropped = [], set(), 0
    for item in context:
        key = (item["kind"], item["relates_to"], item["path"], item["line"])
        if key in seen_keys:
            continue
        seen_keys.add(key)
        if len(unique) < MAX_CONTEXT_PER_FINDING:
            unique.append(item)
        else:
            dropped += 1
    if dropped or len(caller_items) > MAX_CALLERS_PER_NAME * len(names):
        truncated = True
    return unique, truncated

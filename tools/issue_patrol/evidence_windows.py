"""Bounded, line-addressable Go bodies from pinned Git objects, not a semantic graph.

Lexical braces ignore comments and strings. Unsupported/ambiguous declarations are
skipped rather than claiming a complete function. Non-Go sources remain retrieval
hits only. Omitted ranges are explicit and must not be inferred as absent code.
"""
import re

VERSION = 1
MAX_FUNCTIONS = 6
MAX_LINES = 240
MAX_FUNCTION_LINES = 64
MAX_CHARS = 24000
HEADER = re.compile(r"^func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)\s*[\[(]", re.M)
BRANCH = re.compile(r"\b(?:if|else|switch|case|default|select|for)\b")


def mask_literals(text):
    """Replace comment/string characters with spaces, preserving offsets/newlines."""
    out = list(text)
    i = 0
    while i < len(text):
        end = None
        if text.startswith('//', i):
            end = text.find('\n', i)
            if end < 0:
                end = len(text)
        elif text.startswith('/*', i):
            end = text.find('*/', i + 2)
            end = len(text) if end < 0 else end + 2
        elif text[i] in ('"', "'", '`'):
            quote, end = text[i], i + 1
            while end < len(text):
                if quote != '`' and text[end] == '\\':
                    end += 2
                    continue
                if text[end] == quote:
                    end += 1
                    break
                end += 1
        if end is None:
            i += 1
            continue
        for j in range(i, min(end, len(text))):
            if text[j] != '\n':
                out[j] = ' '
        i = end
    return ''.join(out)


def go_functions(lines):
    text = mask_literals('\n'.join(lines))
    functions = []
    for match in HEADER.finditer(text):
        parens = brackets = 0
        opening = None
        for i in range(match.start(), len(text)):
            char = text[i]
            if char == '(':
                parens += 1
            elif char == ')':
                parens -= 1
            elif char == '[':
                brackets += 1
            elif char == ']':
                brackets -= 1
            elif char == '{' and parens == brackets == 0:
                # Anonymous struct/interface return types need a real Go parser.
                if not re.search(r'\b(?:struct|interface)\s*$', text[match.start():i]):
                    opening = i
                break
            elif char == '\n' and parens == brackets == 0 and i > match.end():
                # A bodyless declaration must not consume the next declaration.
                if not text[match.start():i].rstrip().endswith(','):
                    break
        if opening is None:
            continue
        depth = 0
        for i in range(opening, len(text)):
            if text[i] == '{':
                depth += 1
            elif text[i] == '}':
                depth -= 1
                if depth == 0:
                    functions.append((match.group(1), text.count('\n', 0, match.start()) + 1,
                                      text.count('\n', 0, i) + 1))
                    break
    return functions


def locate(lines, functions, line):
    for fn in functions:
        if fn[1] <= line <= fn[2]:
            return fn
    # Associate a short doc comment with the following function, never the previous one.
    if 0 < line <= len(lines) and lines[line - 1].lstrip().startswith('//'):
        for fn in functions:
            if line < fn[1] <= line + 5 and all(not s.strip() or s.lstrip().startswith('//')
                                             for s in lines[line - 1:fn[1] - 1]):
                return fn
    return None


def omitted_ranges(start, end, selected):
    ranges = []
    for line in range(start, end + 1):
        if line in selected:
            continue
        if ranges and ranges[-1][1] == line - 1:
            ranges[-1][1] = line
        else:
            ranges.append([line, line])
    return ranges


def select_lines(lines, start, end, hits, limit):
    if end - start + 1 <= limit:
        return list(range(start, end + 1))
    code = mask_literals('\n'.join(lines)).splitlines()
    chosen = []
    def add(lo, hi):
        for n in range(max(start, lo), min(end, hi) + 1):
            if n not in chosen and len(chosen) < limit:
                chosen.append(n)
    add(start, start + 2)
    # Include ancestors that guard the hit, even if the condition is far above it.
    stack, ancestors, cases = [], set(), {}
    for n in range(start, end + 1):
        if re.match(r'\s*(?:case\b|default\s*:)', code[n - 1]):
            cases[len(stack)] = n
        if n in hits:
            ancestors.update(stack)
            ancestors.update(cases.values())
        for char in code[n - 1]:
            if char == '{':
                stack.append(n)
            elif char == '}' and stack:
                cases.pop(len(stack), None)
                stack.pop()
    for n in hits:
        add(n - 3, n + 3)
    for n in sorted(ancestors, key=lambda n: min(abs(n - h) for h in hits)):
        add(n - 2, n + 2)
    branches = [n for n in range(start, end + 1) if BRANCH.search(code[n - 1])]
    for n in sorted(branches, key=lambda n: min(abs(n - h) for h in hits)):
        add(n - 1, n + 3)
    add(end - 2, end)
    return sorted(chosen)


def collect(repo, commit, evidence, context, issue_text, show, redact):
    files, candidates = {}, {}
    skipped = []
    for hit in evidence + [c for c in context if c.get('kind') == 'callee']:
        path, line = hit['path'], hit['line']
        if not path.endswith('.go'):
            continue
        if path not in files:
            try:
                lines = show(repo, 'show', commit + ':' + path).decode('utf-8', 'replace').splitlines()
                files[path] = (lines, go_functions(lines))
            except (RuntimeError, OSError):
                files[path] = ([], [])
        lines, functions = files[path]
        fn = locate(lines, functions, line)
        if fn is None:
            skipped.append({'path': path, 'line': line, 'reason': 'no_supported_function'})
            continue
        name, start, end = fn
        key = (path, start)
        entry = candidates.setdefault(key, {'path': path, 'symbol': name, 'start': start, 'end': end,
                                           'hits': [], 'direct': False})
        entry['direct'] |= hit in evidence
        if start <= line <= end and line not in entry['hits']:
            entry['hits'].append(line)
    ranked = sorted(candidates.values(), key=lambda c: (
        -int(c['symbol'] in issue_text), c['path'].endswith('_test.go'), not c['direct'],
        -len(c['hits']), c['path'], c['start']))
    blocks, used_lines, used_chars = [], 0, 0
    for candidate in ranked[:MAX_FUNCTIONS]:
        path, start, end = candidate['path'], candidate['start'], candidate['end']
        lines = files[path][0]
        selected = select_lines(lines, start, end, candidate['hits'] or [start],
                                min(MAX_FUNCTION_LINES, MAX_LINES - used_lines))
        entries = []
        for n in selected:
            raw = redact(lines[n - 1])
            snippet = raw[:240]
            if used_chars + len(snippet) > MAX_CHARS:
                continue
            entries.append({'path': path, 'line': n, 'snippet': snippet,
                            'snippet_truncated': len(raw) > len(snippet)})
            used_chars += len(snippet)
        used_lines += len(entries)
        omitted = omitted_ranges(start, end, {e['line'] for e in entries})
        blocks.append({'path': path, 'symbol': candidate['symbol'], 'start': start, 'end': end,
                       'complete': not omitted and not any(e['snippet_truncated'] for e in entries),
                       'omitted_ranges': omitted, 'lines': entries})
    return {'version': VERSION, 'blocks': blocks, 'skipped': skipped,
            'truncated': len(ranked) > len(blocks) or any(not b['complete'] for b in blocks),
            'omitted_functions': max(0, len(ranked) - len(blocks))}

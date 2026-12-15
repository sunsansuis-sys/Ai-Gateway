import unittest

import evidence_windows as windows


class EvidenceWindowsTest(unittest.TestCase):
    def collect(self, files, hits, text='Target', context=None):
        def show(repo, command, obj):
            self.assertTrue(obj.startswith('fixed:'))
            return files[obj.split(':', 1)[1]].encode()
        return windows.collect(None, 'fixed', hits, context or [], text, show,
                               lambda s: s.replace('SECRET', '[REDACTED]'))

    def test_braces_in_literals_comments_and_one_line_functions(self):
        lines = ['package p', 'func First() {', ' s := `}', ' func Fake() {`',
                 ' // }', ' /* { } */', ' if s != "}" { println("{") }', '}',
                 'var outside = 1', '// Target documents the following function.',
                 'func Target() { println("ok") }']
        functions = windows.go_functions(lines)
        self.assertEqual(functions, [('First', 2, 8), ('Target', 11, 11)])
        self.assertIsNone(windows.locate(lines, functions, 9))
        self.assertEqual(windows.locate(lines, functions, 10), ('Target', 11, 11))

    def test_unsupported_signature_and_bodyless_declaration_do_not_steal_next_body(self):
        lines = ['package p', 'func Native()', 'func Complex() struct { X int } { return struct { X int }{} }',
                 'func Target(', ' value int,', ') bool {', ' return value > 0', '}']
        self.assertEqual(windows.go_functions(lines), [('Target', 4, 8)])

    def test_full_small_body_has_real_line_addresses_and_redaction(self):
        source = 'package p\nfunc Target(v int) bool {\n if v > 3 {\n  println("SECRET")\n  return true\n }\n return false\n}\n'
        result = self.collect({'a.go': source}, [{'path': 'a.go', 'line': 2}])
        block = result['blocks'][0]
        self.assertTrue(block['complete'])
        self.assertEqual([e['line'] for e in block['lines']], list(range(2, 9)))
        self.assertIn('[REDACTED]', block['lines'][2]['snippet'])

    def test_large_body_keeps_distant_guard_and_explicit_gaps(self):
        lines = ['package p', 'func Target(v bool) {', ' if v {'] + ['  println(0)'] * 150
        lines += ['  DoWork()', ' }', '}']
        hit = lines.index('  DoWork()') + 1
        result = self.collect({'a.go': '\n'.join(lines)}, [{'path': 'a.go', 'line': hit}])
        block = result['blocks'][0]
        provided = {e['line'] for e in block['lines']}
        self.assertIn(3, provided)
        self.assertIn(hit, provided)
        self.assertFalse(block['complete'])
        omitted = {n for a, b in block['omitted_ranges'] for n in range(a, b + 1)}
        self.assertEqual(provided | omitted, set(range(2, len(lines) + 1)))
        self.assertFalse(provided & omitted)

    def test_same_name_in_different_files_not_collapsed_and_budgets_hold(self):
        files = {f'f{i}.go': 'package p\nfunc Target() {\n' + ' println("' + 'x' * 230 + '")\n' +
                 '\n'.join(' println(1)' for _ in range(50)) + '\n}\n' for i in range(9)}
        result = self.collect(files, [{'path': p, 'line': 2} for p in files])
        self.assertEqual(len(result['blocks']), windows.MAX_FUNCTIONS)
        self.assertEqual(result['omitted_functions'], 3)
        self.assertEqual(len({b['path'] for b in result['blocks']}), windows.MAX_FUNCTIONS)
        entries = [e for b in result['blocks'] for e in b['lines']]
        self.assertLessEqual(len(entries), windows.MAX_LINES)
        self.assertLessEqual(sum(len(e['snippet']) for e in entries), windows.MAX_CHARS)
        self.assertTrue(result['truncated'])

    def test_distant_switch_case_is_kept_with_the_hit(self):
        lines = ['package p', 'func Target(v int) {', ' switch v {', ' case 503:']
        lines += ['  println(0)'] * 100 + ['  BlockAccount()', ' }', '}']
        hit = lines.index('  BlockAccount()') + 1
        result = self.collect({'a.go': '\n'.join(lines)}, [{'path': 'a.go', 'line': hit}])
        provided = {e['line'] for e in result['blocks'][0]['lines']}
        self.assertTrue({3, 4, hit}.issubset(provided))


if __name__ == '__main__':
    unittest.main()

#!/usr/bin/env python3
"""Tests for scripts/scan_manifest_regexes.py: stale global exclusions
(a global_exclude path removed or renamed upstream) must be diagnostics,
never a KeyError crash (review of PR #7551, finding 2, MEDIUM).

Run: python3 scripts/test/scan_manifest_regexes_test.py
"""
import contextlib
import importlib.util
import io
import json
import os
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPTS = os.path.join(HERE, "..")
# the scanner does a plain `import mutation_buckets`; make the sibling
# module importable the same way the workflow does (scripts/ in path)
sys.path.insert(0, SCRIPTS)
_spec = importlib.util.spec_from_file_location(
    "scan_manifest_regexes",
    os.path.join(SCRIPTS, "scan_manifest_regexes.py"))
sm = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(sm)

# baseline: buckets own a/b/c, d.go is genuinely excluded, everything in
# the tree is owned exactly once (or globally excluded)
BASE_TREE = ["a.go", "b.go", "c.go", "d.go"]
BUCKETS = {"service-1": ["a.go"], "service-2": ["b.go"],
           "service-3": ["c.go"]}


def _tree_file(d, files):
    p = os.path.join(d, "tree.txt")
    with open(p, "w", encoding="utf-8") as fh:
        fh.write("\n".join(files) + "\n")
    return p


def _manifest_file(d, ge):
    p = os.path.join(d, "manifest.json")
    with open(p, "w", encoding="utf-8") as fh:
        json.dump({"buckets": BUCKETS, "global_exclude": ge}, fh)
    return p


def _run(manifest, tree, planned=False):
    argv = ["--manifest", manifest, "--tree", tree]
    if planned:
        argv.append("--planned")
    out, err = io.StringIO(), io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        rc = sm.main(argv)
    return rc, out.getvalue(), err.getvalue()


class StaleGlobalExclusions(unittest.TestCase):
    """Removed/renamed files in global_exclude: diagnostics, no KeyError,
    consistent with the planner's stale_exclusions contract."""

    def setUp(self):
        self.d = tempfile.mkdtemp()

    def test_removed_excluded_file_is_diagnostic_not_crash(self):
        # x.go globally excluded, but removed upstream: neither mode may
        # raise; ownership of the remaining tree is intact -> PASS
        # (d.go stays genuinely excluded, so the rest is owned)
        mf = _manifest_file(self.d, ["d.go", "x.go"])
        tp = _tree_file(self.d, BASE_TREE)
        for planned in (False, True):
            rc, out, _ = _run(mf, tp, planned=planned)
            self.assertEqual(rc, 0, out)
            self.assertIn("VERDICT: PASS", out)
            self.assertIn("DIAG: stale global_exclude", out)
            self.assertIn("- x.go", out)

    def test_removed_stale_alternative_not_counted_as_noop(self):
        # in raw-manifest mode the stale path appears as a regex
        # alternative matching 0 tree files; it must be reported as a
        # stale diagnostic, NOT as a silent no-op (which would FAIL)
        mf = _manifest_file(self.d, ["d.go", "x.go"])
        tp = _tree_file(self.d, BASE_TREE)
        rc, out, _ = _run(mf, tp, planned=False)
        self.assertEqual(rc, 0)
        self.assertIn("silent no-ops: none", out)
        self.assertIn("alternatives that matched 0 tree files: 3", out)

    def test_renamed_excluded_file_fails_loudly_in_manifest_mode(self):
        # x.go renamed to y.go: the manifest still excludes x.go, and
        # y.go is owned by nobody -> the strict manifest scan fails
        # loudly (drift bug), but WITHOUT a KeyError crash
        mf = _manifest_file(self.d, ["d.go", "x.go"])
        tp = _tree_file(self.d, BASE_TREE + ["y.go"])
        rc, out, _ = _run(mf, tp, planned=False)
        self.assertEqual(rc, 1)
        self.assertIn("VERDICT: FAIL", out)
        self.assertIn("every other file owned by exactly one bucket: False",
                      out)

    def test_renamed_excluded_file_passes_in_planned_mode(self):
        # the CI mode: the planner owns y.go before the scan, the stale
        # x.go stays a diagnostic -> PASS
        mf = _manifest_file(self.d, ["d.go", "x.go"])
        tp = _tree_file(self.d, BASE_TREE + ["y.go"])
        rc, out, _ = _run(mf, tp, planned=True)
        self.assertEqual(rc, 0)
        self.assertIn("VERDICT: PASS", out)
        self.assertIn("DIAG: stale global_exclude", out)

    def test_removed_and_renamed_together_no_keyerror(self):
        # x.go removed upstream AND old.go renamed to y.go, both still in
        # global_exclude: no exception, planned mode passes
        mf = _manifest_file(self.d, ["d.go", "x.go", "old.go"])
        tp = _tree_file(self.d, BASE_TREE + ["y.go"])
        rc, out, _ = _run(mf, tp, planned=True)
        self.assertEqual(rc, 0)
        self.assertIn("VERDICT: PASS", out)
        self.assertIn("- x.go", out)
        self.assertIn("- old.go", out)

    def test_baseline_pass_without_stale(self):
        # sanity: a consistent manifest and tree pass in both modes
        mf = _manifest_file(self.d, ["d.go"])
        tp = _tree_file(self.d, BASE_TREE)
        for planned in (False, True):
            rc, out, _ = _run(mf, tp, planned=planned)
            self.assertEqual(rc, 0, out)
            self.assertIn("VERDICT: PASS", out)
            self.assertNotIn("DIAG: stale global_exclude", out)


if __name__ == "__main__":
    unittest.main(verbosity=2)

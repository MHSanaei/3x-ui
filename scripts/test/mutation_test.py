#!/usr/bin/env python3
"""Unit tests for the mutation workflow helper scripts."""
import contextlib
import importlib.util
import io
import json
import os
import re
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))


def _load(name, filename):
    spec = importlib.util.spec_from_file_location(
        name, os.path.join(ROOT, "scripts", filename))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


pb = _load("mutation_buckets", "mutation_buckets.py")
rg = _load("report_guard", "report_guard.py")


def _write(path, text):
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(text)
    return path


def _doc(files, **top):
    base = {"mutants_total": 0, "mutants_killed": 0, "mutants_lived": 0,
            "mutants_not_covered": 0, "mutants_not_viable": 0,
            "mutants_timed_out": 0, "mutants_errored": 0, "elapsed_time": 1.0,
            "test_efficacy": 0.0, "files": files}
    base.update(top)
    return base


def _mut(status):
    return {"status": status, "line": 1, "index": 1, "operator": "OP",
            "function": "f"}


class PlannerTests(unittest.TestCase):
    def test_new_files_use_least_load_and_natural_tie_break(self):
        manifest = {"buckets": {"service-1": ["a.go"], "service-2": ["b.go"],
                                "service-10": ["c.go"]},
                    "global_exclude": ["stale_exclude.go"]}
        tree = ["a.go", "b.go", "c.go", "n1.go", "n2.go"]
        res = pb.plan(manifest, tree)
        self.assertEqual(res["assignments"], {
            "service-1": ["a.go", "n1.go"],
            "service-2": ["b.go", "n2.go"],
            "service-10": ["c.go"]})
        self.assertEqual(res["stale_exclusions"], ["stale_exclude.go"])

    def test_deleted_hint_is_diagnostic(self):
        manifest = {"buckets": {"service-1": ["a.go", "gone.go"]},
                    "global_exclude": []}
        res = pb.plan(manifest, ["a.go"])
        self.assertEqual(res["deleted_hints"], ["gone.go"])
        self.assertEqual(res["assignments"], {"service-1": ["a.go"]})

    def test_duplicate_ownership_rejected(self):
        manifest = {"buckets": {"service-1": ["a.go"], "service-2": ["a.go"]},
                    "global_exclude": []}
        with self.assertRaisesRegex(ValueError, "duplicate ownership"):
            pb.plan(manifest, ["a.go"])

    def test_bucket_exclusion_overlap_rejected(self):
        manifest = {"buckets": {"service-1": ["a.go"]},
                    "global_exclude": ["a.go"]}
        with self.assertRaisesRegex(ValueError, "overlap"):
            pb.plan(manifest, ["a.go"])

    def test_expect_buckets_mismatch_rejected(self):
        manifest = {"buckets": {"service-1": [], "service-2": []},
                    "global_exclude": []}
        with self.assertRaisesRegex(ValueError, "fixed matrix range"):
            pb.plan(manifest, [], expect_buckets=1)

    def test_unknown_or_empty_bucket_in_exclude_cli_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            manifest = _write(
                os.path.join(tmp, "m.json"),
                json.dumps({"buckets": {"service-1": ["a.go"],
                                        "service-2": []},
                            "global_exclude": []}))
            tree = _write(os.path.join(tmp, "tree.txt"), "a.go\n")
            for bucket in ("service-9", "service-2"):
                stderr = io.StringIO()
                with contextlib.redirect_stderr(stderr):
                    rc = pb.main(["exclude", manifest, tree, bucket])
                self.assertEqual(rc, 1)
                self.assertIn("FATAL:", stderr.getvalue())

    def test_build_exclude_regex_is_anchored_and_escaped(self):
        manifest = {"buckets": {"service-1": ["a+x.go", "b.go"],
                                "service-2": ["other.go"]},
                    "global_exclude": ["skip.go"]}
        assignments = {"service-1": ["a+x.go", "b.go"],
                       "service-2": ["other.go"]}
        tree = ["a+x.go", "b.go", "other.go", "skip.go"]
        rx = pb.build_exclude_regex(manifest, assignments, tree, "service-1")
        self.assertEqual(rx, r"^(other\.go|skip\.go)$")
        self.assertTrue(re.search(rx, "other.go"))
        self.assertTrue(re.search(rx, "skip.go"))
        self.assertIsNone(re.search(rx, "a+x.go"))
        self.assertIsNone(re.search(rx, "b.go"))
        self.assertIsNone(re.search(rx, "xother.go"))

    def test_single_bucket_without_exclusions_returns_empty_regex(self):
        manifest = {"buckets": {"service-1": ["a.go"]}, "global_exclude": []}
        self.assertEqual(pb.build_exclude_regex(
            manifest, {"service-1": ["a.go"]}, ["a.go"], "service-1"), "")

    def test_real_manifest_covers_service_tree(self):
        with open(os.path.join(ROOT, ".github", "mutation",
                               "service-buckets.json"), encoding="utf-8") as fh:
            manifest = json.load(fh)
        tree = pb.load_tree(os.path.join(ROOT, "internal", "web", "service"))
        res = pb.plan(manifest, tree, expect_buckets=12)
        assigned = set(f for files in res["assignments"].values() for f in files)
        excluded = set(manifest["global_exclude"]) & set(tree)
        self.assertEqual(assigned | excluded, set(tree))
        self.assertEqual(assigned & excluded, set())
        self.assertEqual(len(res["assignments"]), 12)


class GuardTests(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.report_path = os.path.join(self._tmp.name, "report.json")
        self.log_path = _write(os.path.join(self._tmp.name, "gremlins.log"),
                               "log noise\n")

    def test_valid_report_with_zero_exit_passes(self):
        files = [{"file_name": "a.go",
                  "mutations": [_mut("KILLED"), _mut("LIVED")]}]
        _write(self.report_path, json.dumps(_doc(
            files, mutants_total=2, mutants_killed=1, mutants_lived=1)))
        ok, verdict, details, _ = rg.guard(self.report_path, self.log_path, 0)
        self.assertTrue(ok)
        self.assertEqual(verdict, "VALID")
        self.assertEqual(details["status_counts"], {"KILLED": 1, "LIVED": 1})

    def test_no_mutants_report_with_zero_exit_passes(self):
        _write(self.report_path, json.dumps(_doc([])))
        ok, verdict, _, _ = rg.guard(self.report_path, self.log_path, 0)
        self.assertTrue(ok)
        self.assertEqual(verdict, "NO_MUTANTS_OK")

    def test_missing_report_with_marker_and_zero_exit_passes(self):
        _write(self.log_path, "start\n%s\nend\n" % rg.NO_MUTANTS_MARKER)
        ok, verdict, _, _ = rg.guard(self.report_path, self.log_path, 0)
        self.assertTrue(ok)
        self.assertEqual(verdict, "NO_MUTANTS_NO_REPORT")

    def test_valid_report_with_nonzero_exit_fails(self):
        files = [{"file_name": "a.go", "mutations": [_mut("KILLED")]}]
        _write(self.report_path, json.dumps(_doc(
            files, mutants_total=1, mutants_killed=1)))
        for code in (1, 2):
            ok, verdict, _, lines = rg.guard(self.report_path, self.log_path,
                                             code)
            self.assertFalse(ok)
            self.assertEqual(verdict, "NONZERO_EXIT")
            self.assertIn("FAIL: gremlins exited %d" % code, lines[0])

    def test_missing_or_unparsable_exit_code_fails(self):
        files = [{"file_name": "a.go", "mutations": [_mut("KILLED")]}]
        _write(self.report_path, json.dumps(_doc(
            files, mutants_total=1, mutants_killed=1)))
        for argv in (
            [self.report_path, "--log", self.log_path],
            [self.report_path, "--log", self.log_path, "--exit-code", ""],
            [self.report_path, "--log", self.log_path, "--exit-code", "x"],
        ):
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(rg.main(argv), 1)
        ok, verdict, _, _ = rg.guard(self.report_path, self.log_path, None)
        self.assertFalse(ok)
        self.assertEqual(verdict, "NONZERO_EXIT")

    def test_missing_report_without_marker_fails(self):
        ok, verdict, _, lines = rg.guard(self.report_path, self.log_path, 0)
        self.assertFalse(ok)
        self.assertEqual(verdict, "MISSING")
        self.assertIn("FAIL:", lines[0])

    def test_empty_invalid_and_foreign_reports_fail(self):
        for raw, expected in (("", "EMPTY"), ("{not json", "MALFORMED"),
                              ('{"hello": "world"}', "FOREIGN"),
                              ('{"files": []}', "MALFORMED")):
            _write(self.report_path, raw)
            ok, verdict, _, _ = rg.guard(self.report_path, self.log_path, 0)
            self.assertFalse(ok)
            self.assertEqual(verdict, expected)

    def test_non_list_or_non_dict_mutations_are_malformed(self):
        for mutations in (None, 5, [None]):
            _write(self.report_path, json.dumps(_doc(
                [{"file_name": "a.go", "mutations": mutations}])))
            ok, verdict, _, _ = rg.guard(self.report_path, self.log_path, 0)
            self.assertFalse(ok)
            self.assertEqual(verdict, "MALFORMED")

    def test_counter_discrepancy_is_reported(self):
        files = [{"file_name": "a.go", "mutations": [_mut("KILLED")]}]
        _write(self.report_path, json.dumps(_doc(files)))
        ok, verdict, details, _ = rg.guard(self.report_path, self.log_path, 0)
        self.assertTrue(ok)
        self.assertEqual(verdict, "VALID")
        self.assertEqual(
            details["counter_discrepancies"],
            ["mutants_total: report says 0, mutations[] recount gives 1",
             "mutants_killed: report says 0, mutations[] recount gives 1"])

    def test_exec_errors_warn_and_pass_with_zero_exit(self):
        files = [{"file_name": "a.go",
                  "mutations": [_mut("ERRORED"), _mut("TIMED OUT")]}]
        _write(self.report_path, json.dumps(_doc(
            files, mutants_total=2, mutants_errored=1, mutants_timed_out=1)))
        ok, verdict, details, lines = rg.guard(self.report_path, self.log_path,
                                               0)
        self.assertTrue(ok)
        self.assertEqual(verdict, "EXEC_ERRORS")
        self.assertEqual(details["status_counts"],
                         {"ERRORED": 1, "TIMED OUT": 1})
        self.assertTrue(any(line.startswith("WARN:") for line in lines))


if __name__ == "__main__":
    unittest.main()

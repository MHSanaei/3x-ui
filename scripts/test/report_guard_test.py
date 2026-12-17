#!/usr/bin/env python3
"""Tests for scripts/report_guard.py: the required report verdicts, the
counter-discrepancy semantics discovered in the 3G experiment, and the
ERRORED cause attribution (limit / infra-kill / timeout / other).

Run: python3 scripts/test/report_guard_test.py
"""
import importlib.util
import json
import os
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location(
    "report_guard", os.path.join(HERE, "..", "report_guard.py"))
rg = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(rg)


def doc(files, **top):
    base = {"mutants_total": 0, "mutants_killed": 0, "mutants_lived": 0,
            "mutants_not_covered": 0, "mutants_timed_out": 0,
            "mutants_errored": 0, "mutants_not_viable": 0,
            "elapsed_time": 42.0, "test_efficacy": 0.0,
            "files": files}
    base.update(top)
    return base


def mut(status, line=10, idx=1, op="ARITHMETIC_BASE", fn="pkg.Foo"):
    return {"status": status, "line": line, "index": idx, "operator": op,
            "function": fn, "is_covered": True}


class Verdicts(unittest.TestCase):
    def test_valid_report(self):
        files = [{"file_name": "a.go", "mutations": [mut("KILLED"),
                                                     mut("LIVED")]}]
        ok, verdict, det, _ = rg.guard(_tmp(doc(files, mutants_total=2,
                                                mutants_killed=1)))
        self.assertTrue(ok)
        self.assertEqual(verdict, "VALID")
        self.assertEqual(det["status_counts"], {"KILLED": 1, "LIVED": 1})

    def test_no_mutants_is_ok(self):
        ok, verdict, det, _ = rg.guard(_tmp(doc([])))
        self.assertTrue(ok)
        self.assertEqual(verdict, "NO_MUTANTS_OK")

    def test_no_mutants_report_shape(self):
        files = [{"file_name": "empty.go", "mutations": []}]
        ok, verdict, _, _ = rg.guard(_tmp(doc(files)))
        self.assertTrue(ok)
        self.assertEqual(verdict, "NO_MUTANTS_OK")

    def test_missing_report_fails(self):
        ok, verdict, _, lines = rg.guard("/nonexistent/nope.json")
        self.assertFalse(ok)
        self.assertEqual(verdict, "MISSING")
        self.assertIn("FAIL", lines[0])

    def test_empty_report_fails(self):
        with tempfile.NamedTemporaryFile("w", suffix=".json",
                                         delete=False) as fh:
            fh.write("")
            p = fh.name
        ok, verdict, _, _ = rg.guard(p)
        self.assertFalse(ok)
        self.assertEqual(verdict, "EMPTY")

    def test_malformed_json_fails(self):
        with tempfile.NamedTemporaryFile("w", suffix=".json",
                                         delete=False) as fh:
            fh.write("{not json")
            p = fh.name
        ok, verdict, _, _ = rg.guard(p)
        self.assertFalse(ok)
        self.assertEqual(verdict, "MALFORMED")

    def test_foreign_json_fails(self):
        p = _tmp({"hello": "world"})
        ok, verdict, _, _ = rg.guard(p)
        self.assertFalse(ok)
        self.assertEqual(verdict, "FOREIGN")


class ErroredSemantics(unittest.TestCase):
    def test_errored_mutant_named_and_counter_discrepancy(self):
        # Exact 3G-experiment situation: one ERRORED mutant, top-level
        # counters ignore it (mutants_total stayed 0).
        files = [{"file_name": "internal/web/service/restore_listeners_pg.go",
                  "mutations": [mut("ERRORED", 84, 2, "INCREMENT_DECREMENT",
                                    "pgCopyUnescape")]}]
        ok, verdict, det, lines = rg.guard(_tmp(doc(files)))
        self.assertTrue(ok)  # default: warn, not fail
        self.assertEqual(verdict, "EXEC_ERRORS")
        self.assertEqual(det["errored"],
                         ["internal/web/service/restore_listeners_pg.go:"
                          "pgCopyUnescape:INCREMENT_DECREMENT#2 (line 84)"])
        self.assertTrue(any("mutants_total: report says 0, mutations[] "
                            "recount gives 1" in d
                            for d in det["counter_discrepancies"]))
        self.assertTrue(any("ERRORED mutant" in ln for ln in lines))

    def test_fail_on_errored_switch(self):
        files = [{"file_name": "a.go", "mutations": [mut("ERRORED")]}]
        ok, _, _, _ = rg.guard(_tmp(doc(files)), fail_on_errored=True)
        self.assertFalse(ok)

    def test_timed_out_flagged(self):
        files = [{"file_name": "a.go", "mutations": [mut("TIMED OUT")]}]
        ok, verdict, det, _ = rg.guard(_tmp(doc(files)))
        self.assertTrue(ok)
        self.assertEqual(verdict, "EXEC_ERRORS")
        self.assertEqual(len(det["timed_out"]), 1)

    def test_clean_counters_no_note_needed(self):
        files = [{"file_name": "a.go", "mutations": [mut("KILLED")]}]
        _, verdict, det, _ = rg.guard(_tmp(doc(files, mutants_total=1,
                                              mutants_killed=1)))
        self.assertEqual(verdict, "VALID")
        self.assertEqual(det["counter_discrepancies"], [])


class Structure(unittest.TestCase):
    def test_unknown_status_is_malformed(self):
        files = [{"file_name": "a.go", "mutations": [mut("WEIRD")]}]
        ok, verdict, det, _ = rg.guard(_tmp(doc(files)))
        self.assertFalse(ok)
        self.assertEqual(verdict, "MALFORMED")

    def test_file_without_name_is_malformed(self):
        p = _tmp(doc([{"mutations": []}]))
        ok, verdict, _, _ = rg.guard(p)
        self.assertFalse(ok)
        self.assertEqual(verdict, "MALFORMED")

    def test_entry_without_mutations_key_counts_as_zero(self):
        files = [{"file_name": "a.go"}]
        ok, verdict, det, _ = rg.guard(_tmp(doc(files)))
        self.assertTrue(ok)
        self.assertEqual(verdict, "NO_MUTANTS_OK")
        self.assertEqual(det["mutations_total"], 0)


class NoMutantsNoReport(unittest.TestCase):
    """C2a evidence: gremlins v0.8.0 exits 0 and writes NO report when the
    scope has 0 mutants; the log contains an exact marker line."""

    MARKER = "No mutants in scope: nothing was tested."

    def _log(self, text):
        fd, p = tempfile.mkstemp(suffix=".log", text=True)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(text)
        return p

    def test_marker_plus_exit0_accepted(self):
        lp = self._log("Starting...\n" + self.MARKER + "\n")
        ok, verdict, _, lines = rg.guard("/nonexistent/x.json",
                                         log_path=lp, gremlins_exit=0)
        self.assertTrue(ok)
        self.assertEqual(verdict, "NO_MUTANTS_NO_REPORT")

    def test_marker_with_nonzero_exit_fails(self):
        lp = self._log(self.MARKER + "\n")
        ok, verdict, _, _ = rg.guard("/nonexistent/x.json",
                                     log_path=lp, gremlins_exit=1)
        self.assertFalse(ok)
        self.assertEqual(verdict, "MISSING")

    def test_marker_without_exit_code_fails(self):
        lp = self._log(self.MARKER + "\n")
        ok, verdict, _, _ = rg.guard("/nonexistent/x.json", log_path=lp)
        self.assertFalse(ok)
        self.assertEqual(verdict, "MISSING")

    def test_without_log_fails(self):
        ok, verdict, _, _ = rg.guard("/nonexistent/x.json", gremlins_exit=0)
        self.assertFalse(ok)
        self.assertEqual(verdict, "MISSING")

    def test_log_without_exact_marker_fails(self):
        lp = self._log("No mutants in scope-ish\n")
        ok, verdict, _, _ = rg.guard("/nonexistent/x.json",
                                     log_path=lp, gremlins_exit=0)
        self.assertFalse(ok)
        self.assertEqual(verdict, "MISSING")


class ErroredAttribution(unittest.TestCase):
    """3G-experiment follow-up: ERRORED causes must be attributed from the
    gremlins log. Real v0.8.0 markers:
      limit:  "ERROR: test run for <f>:<l> ended by --test-memory-limit: it used N MiB of M MiB"
      infra:  "ERROR: test run for <f>:<l> reached no verdict: the test binary was terminated by a signal"
      infra:  "ERROR: test run for <f>:<l> reached no verdict: signal: killed"
    """

    def _log(self, text):
        fd, p = tempfile.mkstemp(suffix=".log", text=True)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(text)
        return p

    def _report(self, line=84):
        files = [{"file_name": "a.go", "mutations": [mut("ERRORED", line)]}]
        return _tmp(doc(files))

    def _run(self, logtext, report=None, line=84, fail=None):
        lp = self._log(logtext)
        rp = report or self._report(line)
        return rg.guard(rp, fail_on_errored=fail, log_path=lp)

    def test_limit_attributed(self):
        ok, verdict, det, lines = self._run(
            "ERROR: test run for a.go:84 ended by --test-memory-limit: "
            "it used 2325 MiB of 2048 MiB")
        self.assertTrue(ok)
        mid = det["errored"][0]
        self.assertEqual(det["causes"][mid][0], "limit")
        self.assertIn("--test-memory-limit", det["causes"][mid][1])
        self.assertTrue(any("[cause=limit]" in ln for ln in lines))

    def test_infra_attributed_full_wording(self):
        ok, _, det, _ = self._run(
            "ERROR: test run for a.go:84 reached no verdict: the test "
            "binary was terminated by a signal")
        self.assertEqual(det["causes"][det["errored"][0]][0], "infra-kill")

    def test_infra_attributed_short_wording(self):
        ok, _, det, _ = self._run(
            "ERROR: test run for a.go:84 reached no verdict: signal: killed")
        self.assertEqual(det["causes"][det["errored"][0]][0], "infra-kill")

    def test_per_mutant_matching(self):
        files = [
            {"file_name": "a.go", "mutations": [mut("ERRORED", 84)]},
            {"file_name": "b.go", "mutations": [mut("ERRORED", 10)]},
        ]
        rp = _tmp(doc(files))
        log = ("ERROR: test run for a.go:84 ended by --test-memory-limit: "
               "it used 2325 MiB of 2048 MiB\n"
               "ERROR: test run for b.go:10 reached no verdict: signal: killed\n")
        ok, verdict, det, _ = rg.guard(rp, log_path=self._log(log))
        self.assertTrue(ok)
        self.assertEqual(len(det["errored"]), 2)
        ca = [v[0] for mid, v in det["causes"].items() if mid.startswith("a.go")]
        cb = [v[0] for mid, v in det["causes"].items() if mid.startswith("b.go")]
        self.assertEqual(ca, ["limit"])
        self.assertEqual(cb, ["infra-kill"])

    def test_fallback_single_errored(self):
        # single ERRORED mutant: one ERROR line in the log suffices even if
        # the reported target spelling differs from the report fields
        ok, _, det, _ = self._run(
            "ERROR: test run for a.go:84:4 reached no verdict: the test "
            "binary was terminated by a signal")
        self.assertEqual(det["causes"][det["errored"][0]][0], "infra-kill")

    def test_no_log_means_other(self):
        ok, _, det, lines = rg.guard(self._report())
        self.assertEqual(det["causes"][det["errored"][0]][0], "other")
        self.assertTrue(any("[cause=other]" in ln for ln in lines))

    def test_timeout_is_own_cause(self):
        files = [{"file_name": "c.go", "mutations": [mut("TIMED OUT")]}]
        ok, verdict, det, lines = rg.guard(_tmp(doc(files)))
        self.assertEqual(det["causes"][det["timed_out"][0]][0], "timeout")
        self.assertTrue(any("[cause=timeout]" in ln for ln in lines))

    def test_fail_on_cause_subset(self):
        log = ("ERROR: test run for a.go:84 ended by --test-memory-limit: "
               "it used 2325 MiB of 2048 MiB")
        # infra/other-only policy: a limit-caused ERRORED must NOT fail
        ok, _, _, lines = self._run(log, fail=["other"])
        self.assertTrue(ok)
        ok, _, _, lines = self._run(log, fail=["infra-kill", "other"])
        self.assertTrue(ok)
        # explicit limit policy fails
        ok, _, _, lines = self._run(log, fail=["limit", "other"])
        self.assertFalse(ok)
        self.assertTrue(any("FAIL" in ln for ln in lines))
        # bare flag fails on any cause
        ok, _, _, _ = self._run(log, fail=True)
        self.assertFalse(ok)

    def test_warn_summary_lists_causes(self):
        log = ("ERROR: test run for a.go:84 ended by --test-memory-limit: "
               "it used 2325 MiB of 2048 MiB")
        ok, _, _, lines = self._run(log)
        self.assertTrue(any("'limit': 1" in ln for ln in lines))


class AttributionRegressions(unittest.TestCase):
    """Regressions found by independent review of the pushed guard:

    - real gremlins logs print file:line:col ("a.go:84:4"); the primary
      matcher must not require a trailing space after the line number;
    - with several ERRORED mutants the fallback is unavailable, so per-
      mutant matching must work on the line:col format;
    - the CLI path must convert the bare --fail-on-errored flag to
      "fail on any cause" (previously it silently matched nothing);
    - an empty --exit-code (upstream step skipped) must not crash.
    """

    def _log(self, text):
        fd, p = tempfile.mkstemp(suffix=".log", text=True)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(text)
        return p

    def _multi_report(self):
        files = [
            {"file_name": "a.go",
             "mutations": [mut("ERRORED", line=84)]},
            {"file_name": "b.go",
             "mutations": [mut("ERRORED", line=565)]},
        ]
        return _tmp(doc(files))

    def test_line_col_format_multi_errored(self):
        lp = self._log(
            "ERROR: test run for a.go:84:4 ended by --test-memory-limit: "
            "it used 2200 MiB of 2048 MiB\n"
            "ERROR: test run for b.go:565:29 reached no verdict: "
            "signal: killed\n")
        rp = self._multi_report()
        ok, _, det, _ = rg.guard(rp, log_path=lp)
        self.assertTrue(ok)
        self.assertEqual(det["cause_counts"], {"infra-kill": 1, "limit": 1})

    def test_line_number_boundary_no_false_match(self):
        # mutants sit at a.go:84 and b.go:100; the only log line is for
        # a.go:841 — with the fallback unavailable (two ERRORED) the
        # matcher must not attribute :841 to the mutant at :84.
        lp = self._log(
            "ERROR: test run for a.go:841 reached no verdict: "
            "signal: killed\n")
        files = [
            {"file_name": "a.go", "mutations": [mut("ERRORED", 84)]},
            {"file_name": "b.go", "mutations": [mut("ERRORED", 100)]},
        ]
        rp = _tmp(doc(files))
        ok, _, det, _ = rg.guard(rp, log_path=lp)
        self.assertTrue(ok)
        self.assertEqual(det["cause_counts"], {"other": 2})

    def test_cli_bare_fail_on_errored_fails(self):
        lp = self._log(
            "ERROR: test run for a.go:84 ended by --test-memory-limit: "
            "it used 2325 MiB of 2048 MiB\n")
        files = [{"file_name": "a.go", "mutations": [mut("ERRORED", 84)]}]
        rp = _tmp(doc(files))
        rc = rg.main([rp, "--log", lp, "--exit-code", "0",
                      "--fail-on-errored"])
        self.assertEqual(rc, 1)

    def test_cli_cause_list_fails(self):
        lp = self._log(
            "ERROR: test run for a.go:84:4 ended by --test-memory-limit: "
            "it used 2325 MiB of 2048 MiB\n")
        files = [{"file_name": "a.go", "mutations": [mut("ERRORED", 84)]}]
        rp = _tmp(doc(files))
        rc = rg.main([rp, "--log", lp, "--exit-code", "0",
                      "--fail-on-errored", "limit,other"])
        self.assertEqual(rc, 1)
        rc = rg.main([rp, "--log", lp, "--exit-code", "0",
                      "--fail-on-errored", "infra-kill"])
        self.assertEqual(rc, 0)

    def test_cli_empty_exit_code_does_not_crash(self):
        # upstream gremlins step skipped -> GITHUB_OUTPUT has no exit_code;
        # the guard must fail cleanly (missing report, unknown exit).
        lp = self._log("No mutants in scope: nothing was tested.\n")
        rc = rg.main(["/nonexistent/report.json", "--log", lp,
                      "--exit-code", ""])
        self.assertEqual(rc, 1)

    def test_empty_exit_code_with_valid_report_is_ok(self):
        files = [{"file_name": "a.go", "mutations": [mut("KILLED")]}]
        rp = _tmp(doc(files, mutants_total=1, mutants_killed=1))
        rc = rg.main([rp, "--exit-code", ""])
        self.assertEqual(rc, 0)


    def test_empty_files_without_schema_is_malformed(self):
        # {"files": []} alone is not a gremlins report: the zero-mutant
        # verdict requires zeroed top-level counters and test_efficacy.
        ok, verdict, _, _ = rg.guard(_tmp({"files": []}))
        self.assertFalse(ok)
        self.assertEqual(verdict, "MALFORMED")

    def test_zero_mutants_with_schema_is_ok(self):
        ok, verdict, _, _ = rg.guard(_tmp(doc([])))
        self.assertTrue(ok)
        self.assertEqual(verdict, "NO_MUTANTS_OK")

    def test_top_level_json_array_fails_cleanly(self):
        # valid JSON, but not an object: clean FAIL, no traceback
        fd, p = tempfile.mkstemp(suffix=".json")
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write("[1, 2, 3]")
        ok, verdict, det, lines = rg.guard(p)
        self.assertFalse(ok)
        self.assertEqual(verdict, "MALFORMED")
        self.assertTrue(any("not an object" in ln for ln in lines))

    def test_top_level_json_string_fails_cleanly(self):
        fd, p = tempfile.mkstemp(suffix=".json")
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write('"hello"')
        ok, verdict, _, _ = rg.guard(p)
        self.assertFalse(ok)
        self.assertEqual(verdict, "MALFORMED")


class GremlinsExitCodeSemantics(unittest.TestCase):
    """Review of PR #7551, finding 1 (MEDIUM): a non-zero gremlins exit
    must fail even when a structurally valid report was left on disk.
    The workflow tolerates gremlins failures (set +e) and delegates the
    verdict to the guard, so a report written by a crashed run must not
    turn the job green. ERRORED/TIMED OUT entries are never recounted
    as KILLED: the status recount in classify() is untouched."""

    def _valid_report(self):
        files = [{"file_name": "a.go", "mutations": [mut("KILLED")]}]
        return _tmp(doc(files, mutants_total=1, mutants_killed=1))

    def test_nonzero_exit_with_valid_report_fails(self):
        rp = self._valid_report()
        ok, verdict, det, lines = rg.guard(rp, gremlins_exit=2)
        self.assertFalse(ok)
        self.assertEqual(verdict, "GREMLINS_FAILED")
        self.assertTrue(any("non-zero" in ln for ln in lines))
        # useful diagnostics are preserved on the failure path
        self.assertEqual(det["status_counts"], {"KILLED": 1})

    def test_nonzero_exit_with_missing_report_fails(self):
        ok, verdict, _, _ = rg.guard("/nonexistent/x.json", gremlins_exit=3)
        self.assertFalse(ok)
        self.assertEqual(verdict, "MISSING")

    def test_zero_exit_with_valid_report_is_ok(self):
        rp = self._valid_report()
        ok, verdict, _, _ = rg.guard(rp, gremlins_exit=0)
        self.assertTrue(ok)
        self.assertEqual(verdict, "VALID")

    def test_no_exit_code_with_valid_report_is_ok(self):
        # manual use without --exit-code: the exit code asserts nothing,
        # exactly as before this fix
        rp = self._valid_report()
        ok, verdict, _, _ = rg.guard(rp)
        self.assertTrue(ok)
        self.assertEqual(verdict, "VALID")

    def test_nonzero_exit_with_no_mutants_report_fails(self):
        # the dangerous combination: an empty scope (e.g. an unknown bucket
        # excluding everything) plus a crashed gremlins -> report says
        # 0 mutants; the job must still fail
        rp = _tmp(doc([]))
        ok, verdict, _, _ = rg.guard(rp, gremlins_exit=1)
        self.assertFalse(ok)
        self.assertEqual(verdict, "GREMLINS_FAILED")

    def test_cli_nonzero_exit_fails_even_with_valid_report(self):
        rp = self._valid_report()
        rc = rg.main([rp, "--exit-code", "2"])
        self.assertEqual(rc, 1)

    def test_cli_zero_exit_with_valid_report_is_ok(self):
        rp = self._valid_report()
        rc = rg.main([rp, "--exit-code", "0"])
        self.assertEqual(rc, 0)

    def test_cli_without_exit_code_is_ok(self):
        # CLI invocation without --exit-code: previous manual behavior
        rp = self._valid_report()
        rc = rg.main([rp])
        self.assertEqual(rc, 0)


class NonObjectMutationEntries(unittest.TestCase):
    """Review of PR #7551, finding 4a (LOW): a mutation record that is not
    an object must yield a controlled MALFORMED verdict, not an unhandled
    AttributeError from m.get('status')."""

    def _report_with_raw_mutation(self, raw):
        fd, p = tempfile.mkstemp(suffix=".json")
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump({"files": [{"file_name": "a.go",
                                  "mutations": [raw]}]}, fh)
        return p

    def test_null_mutation_entry_is_malformed(self):
        ok, verdict, det, _ = rg.guard(self._report_with_raw_mutation(None))
        self.assertFalse(ok)
        self.assertEqual(verdict, "MALFORMED")
        self.assertTrue(any("non-object mutation entry" in p
                            for p in det["structure_problems"]))

    def test_string_mutation_entry_is_malformed(self):
        ok, verdict, _, _ = rg.guard(
            self._report_with_raw_mutation("ERRORED"))
        self.assertFalse(ok)
        self.assertEqual(verdict, "MALFORMED")

    def test_list_mutation_entry_is_malformed(self):
        ok, verdict, _, _ = rg.guard(self._report_with_raw_mutation([1, 2]))
        self.assertFalse(ok)
        self.assertEqual(verdict, "MALFORMED")

    def test_numeric_mutation_entry_is_malformed(self):
        ok, verdict, _, _ = rg.guard(self._report_with_raw_mutation(42))
        self.assertFalse(ok)
        self.assertEqual(verdict, "MALFORMED")


def _tmp(obj):
    fd, p = tempfile.mkstemp(suffix=".json")
    with os.fdopen(fd, "w", encoding="utf-8") as fh:
        json.dump(obj, fh)
    return p


if __name__ == "__main__":
    unittest.main(verbosity=2)

#!/usr/bin/env python3
"""Report guard for gremlins mutation jobs (PR #7551, maintainer P2 §6.4).

Distinguishes the required outcomes (semantics verified experimentally on
gremlins v0.8.0, see the C-suite of the guard experiment):
  - valid gremlins report (JSON with expected structure)       -> OK
  - legitimate no-mutants result, WITH report                  -> OK
  - legitimate no-mutants result, WITHOUT report: gremlins v0.8.0 exits 0,
    writes NO report and prints exactly "No mutants in scope: nothing was
    tested." — accepted only when the job passes the gremlins log AND the
    gremlins exit code 0 to the guard (--log, --exit-code)      -> OK
  - mutants exist but uncovered: report is written with NOT COVERED
    entries and the log says "No mutant was tested."            -> OK
  - missing / empty / malformed / foreign report otherwise      -> FAIL
  - gremlins exited non-zero (--exit-code N, N != 0)            -> FAIL
    (GREMLINS_FAILED), even when a structurally valid report was
    left on disk: the workflow tolerates gremlins failures (set +e)
    and delegates the verdict to this guard, so a report written by
    a crashed run must not turn the job green
  - ERRORED / TIMED OUT mutants present in the report           -> WARN by
    default, with the CAUSE of each ERRORED attributed from the gremlins
    log when --log is given:
      cause=limit      "ended by --test-memory-limit: it used N MiB of M MiB"
      cause=infra-kill "reached no verdict: the test binary was terminated
                        by a signal" / "reached no verdict: signal: killed"
                        (external SIGKILL, e.g. node OOM — not a code defect)
      cause=timeout    TIMED OUT mutants (self-describing)
      cause=other      anything else (default --fail-on-errored candidate)
    --fail-on-errored accepts an optional cause list (e.g.
    "--fail-on-errored limit,other"); a bare flag fails on any cause.

Key implementation fact (verified in the 3G experiment): gremlins v0.8.0
top-level counters do NOT reflect ERRORED mutants of a --mutant run
(mutants_total stayed 0 with one ERRORED entry in files[].mutations[]).
The guard therefore recomputes status counts from files[].mutations[]
and cross-checks them against the top-level counters, reporting any
discrepancy instead of trusting aggregates.

Exit codes: 0 = OK (incl. no-mutants), 1 = FAIL, 2 = usage.
"""

import argparse
import json
import re
import sys

MUTATION_STATUSES = {
    "KILLED", "LIVED", "NOT COVERED", "NOT VIABLE", "RUNNABLE",
    "TIMED OUT", "ERRORED", "SKIPPED",
}
EXEC_ERRORS = ("ERRORED", "TIMED OUT")
NO_MUTANTS_MARKER = "No mutants in scope: nothing was tested."
CAUSE_LIMIT = "limit"
CAUSE_INFRA = "infra-kill"
CAUSE_TIMEOUT = "timeout"
CAUSE_OTHER = "other"
LIMIT_MARKER = "ended by --test-memory-limit"
INFRA_MARKERS = (
    "reached no verdict: the test binary was terminated by a signal",
    "reached no verdict: signal: killed",
)


def _cause_from_log_lines(log_lines, file_name, line, n_errored_total):
    """Attribute one ERRORED mutant via the gremlins log.

    gremlins prints one line per execution-error mutant:
      "ERROR: test run for <file>:<line> ended by --test-memory-limit: ..."
      "ERROR: test run for <file>:<line> reached no verdict: ..."
    Primary match: the mutant's own file:line. Fallback: a single ERRORED
    mutant may take the single ERROR line even if the target string differs.
    """
    if log_lines is None:
        return CAUSE_OTHER, ""
    target = "%s:%s" % (file_name, line)
    # Real gremlins logs print file:line:col ("a.go:84:4"), so the line
    # number must be matched without a trailing-space boundary, but with a
    # digit guard so :84 does not false-match :841.
    hit_re = re.compile(r" for %s(?!\d)" % re.escape(target))
    hit = None
    for ln in log_lines:
        if ln.startswith("ERROR: test run for") and hit_re.search(ln):
            hit = ln
            break
    if hit is None and n_errored_total == 1:
        err_lines = [ln for ln in log_lines
                     if ln.startswith("ERROR: test run for")]
        if len(err_lines) == 1:
            hit = err_lines[0]
    if hit is None:
        return CAUSE_OTHER, ""
    if LIMIT_MARKER in hit:
        return CAUSE_LIMIT, hit.strip()
    for mk in INFRA_MARKERS:
        if mk in hit:
            return CAUSE_INFRA, hit.strip()
    return CAUSE_OTHER, hit.strip()

EXPECTED_TOP = ("mutants_total", "mutants_killed", "elapsed_time",
                "test_efficacy")


def classify(doc, log_lines=None):
    """Classify a parsed report dict. Returns (verdict, details)."""
    if not isinstance(doc, dict):
        return "MALFORMED", {"structure_problems": [
            "top-level JSON is not an object"]}

    problems = []
    files = doc.get("files")
    if not isinstance(files, list):
        return "FOREIGN", ["no 'files' array — not a gremlins report"]

    # Recompute statuses from files[].mutations[] (source of truth).
    # The total ERRORED count is computed first: the single-ERRORED fallback
    # in _cause_from_log_lines must only fire when the whole report really
    # has one ERRORED, not for the first of several.
    n_errored_total = sum(
        1 for entry in files if isinstance(entry, dict)
        for m in entry.get("mutations", []) if isinstance(m, dict)
        and m.get("status") == "ERRORED")
    counts = {}
    errored, timed_out, causes = [], [], {}
    n_files = 0
    for entry in files:
        if not isinstance(entry, dict) or "file_name" not in entry:
            problems.append("files[] entry without file_name")
            continue
        n_files += 1
        muts = entry.get("mutations", [])
        if not isinstance(muts, list):
            problems.append("file %r: 'mutations' is not a list"
                            % entry["file_name"])
            continue
        for m in muts:
            # A mutation record that is not an object is malformed input,
            # not a crash: classify it as MALFORMED instead of raising
            # AttributeError on m.get() (review of PR #7551, finding 4a).
            if not isinstance(m, dict):
                problems.append("file %r: non-object mutation entry: %r"
                                % (entry["file_name"], m))
                continue
            st = m.get("status")
            if st not in MUTATION_STATUSES:
                problems.append("file %r: unknown mutant status %r"
                                % (entry["file_name"], st))
                continue
            counts[st] = counts.get(st, 0) + 1
            if st == "ERRORED":
                mid = _mutant_id(entry["file_name"], m)
                errored.append(mid)
                causes[mid] = _cause_from_log_lines(
                    log_lines, entry["file_name"], m.get("line", "?"),
                    n_errored_total=n_errored_total)
            elif st == "TIMED OUT":
                mid = _mutant_id(entry["file_name"], m)
                timed_out.append(mid)
                causes[mid] = (CAUSE_TIMEOUT, "")

    # Cross-check against top-level counters (they can lie for ERRORED).
    discrepancies = []
    for key, st in (("mutants_total", None), ("mutants_killed", "KILLED"),
                    ("mutants_lived", "LIVED"),
                    ("mutants_not_covered", "NOT COVERED"),
                    ("mutants_not_viable", "NOT VIABLE"),
                    ("mutants_timed_out", "TIMED OUT"),
                    ("mutants_errored", "ERRORED")):
        if key not in doc:
            continue
        top = doc[key]
        if st is None:
            recomputed = sum(counts.values())
        else:
            recomputed = counts.get(st, 0)
        if top != recomputed:
            discrepancies.append(
                "%s: report says %d, mutations[] recount gives %d"
                % (key, top, recomputed))

    details = {
        "files": n_files,
        "mutations_total": sum(counts.values()),
        "status_counts": {k: v for k, v in sorted(counts.items())},
        "errored": errored,
        "timed_out": timed_out,
        "causes": causes,
        "cause_counts": {
            c: sum(1 for v in causes.values() if v[0] == c)
            for c in sorted(set(v[0] for v in causes.values()))
        },
        "structure_problems": problems,
        "counter_discrepancies": discrepancies,
        "test_efficacy": doc.get("test_efficacy"),
        "elapsed_time": doc.get("elapsed_time"),
    }

    if problems:
        return "MALFORMED", details

    if sum(counts.values()) == 0:
        # Strict schema check: a legitimate no-mutants report is a full
        # gremlins report with zeroed top-level counters, not just any JSON
        # with an empty files array ({"files": []} alone is rejected).
        if doc.get("mutants_total") != 0 or "test_efficacy" not in doc:
            problems.append("empty files array but missing/invalid "
                            "top-level gremlins fields (mutants_total, "
                            "test_efficacy)")
            return "MALFORMED", details
        # Gremlins v0.8.0 legitimately writes a report when the scope has
        # no runnable mutants: valid JSON, zero mutation entries.
        return "NO_MUTANTS_OK", details

    if errored or timed_out:
        return "EXEC_ERRORS", details
    return "VALID", details


def _mutant_id(file_name, m):
    return "%s:%s:%s#%s (line %s)" % (
        file_name, m.get("function", "?"), m.get("operator", "?"),
        m.get("index", "?"), m.get("line", "?"))


def _fail_decided(details, fail_on_errored):
    """Decide whether --fail-on-errored triggers for this report.

    fail_on_errored: True/False, or an iterable of causes
    ('limit', 'infra-kill', 'timeout', 'other') to fail on.
    """
    if not fail_on_errored:
        return False, []
    if fail_on_errored is True:
        wanted = None  # any cause
    else:
        wanted = set(fail_on_errored)
    bad = []
    for mid, (cause, _line) in details["causes"].items():
        if wanted is None or cause in wanted:
            bad.append("%s [%s]" % (mid, cause))
    return bool(bad), bad


def guard(report_path, fail_on_errored=False, log_path=None,
          gremlins_exit=None):
    """Guard one report path. Returns (ok, verdict, details, human_lines).

    When the report is missing, the no-mutants outcome is accepted only if
    BOTH the gremlins log contains the exact no-mutants marker AND the
    gremlins exit code was 0. Otherwise the job fails (a green job without
    a report and without proof of no-mutants is exactly the hole the
    maintainer flagged).

    When --exit-code is supplied and non-zero, the job fails with verdict
    GREMLINS_FAILED regardless of the report on disk; classification
    diagnostics are still attached. When --exit-code is not supplied
    (manual use), the exit code asserts nothing, as before.
    """
    lines = []
    try:
        with open(report_path, encoding="utf-8") as fh:
            raw = fh.read()
    except FileNotFoundError:
        marker = False
        if log_path:
            try:
                with open(log_path, encoding="utf-8", errors="replace") as fh:
                    marker = NO_MUTANTS_MARKER in fh.read()
            except OSError:
                marker = False
        if marker and gremlins_exit == 0:
            return True, "NO_MUTANTS_NO_REPORT", {}, [
                "OK: no report, but gremlins log states the exact "
                "no-mutants marker and exit code 0",
                "  marker: %s" % NO_MUTANTS_MARKER,
            ]
        if marker:
            return False, "MISSING", {}, [
                "FAIL: no report and gremlins exit code is %r (non-zero); "
                "the no-mutants marker alone is not enough"
                % (gremlins_exit if gremlins_exit is not None else "unknown")]
        return False, "MISSING", {}, ["FAIL: report file not found: %s"
                                      % report_path]
    except OSError as exc:
        return False, "MALFORMED", {}, ["FAIL: report unreadable: %s" % exc]

    if not raw.strip():
        return False, "EMPTY", {}, ["FAIL: report file is empty: %s"
                                    % report_path]
    try:
        doc = json.loads(raw)
    except json.JSONDecodeError as exc:
        return False, "MALFORMED", {}, [
            "FAIL: report is not valid JSON: %s" % exc]

    log_lines = None
    if log_path:
        try:
            with open(log_path, encoding="utf-8", errors="replace") as fh:
                log_lines = fh.read().splitlines()
        except OSError:
            log_lines = None

    verdict, details = classify(doc, log_lines=log_lines)
    if verdict == "FOREIGN":
        return False, verdict, details, ["FAIL: " + details[0]]
    if verdict == "MALFORMED":
        lines.append("FAIL: report structure problems:")
        lines += ["  - " + p
                  for p in details.get("structure_problems", [])]
        return False, verdict, details, lines
    # A non-zero gremlins exit must fail the job even when a report file
    # exists and looks structurally valid (review of PR #7551, finding 1):
    # the workflow tolerates gremlins failures (set +e) and delegates the
    # verdict to this guard, so a report left on disk by a crashed run
    # must not turn the job green. Diagnostics are still attached.
    if gremlins_exit is not None and gremlins_exit != 0:
        lines.insert(
            0, "FAIL: gremlins exited %d (non-zero); a report on disk does "
               "not make the job green" % gremlins_exit)
        lines.append("  report verdict was: %s" % verdict)
        return False, "GREMLINS_FAILED", details, lines
    if verdict == "NO_MUTANTS_OK":
        lines.append("OK: valid report, 0 mutants (legitimate no-mutants)")
        lines.append("  files: %d, elapsed: %s"
                     % (details["files"], details["elapsed_time"]))
        return True, verdict, details, lines

    if details["counter_discrepancies"]:
        lines.append("NOTE: top-level counters diverge from mutations[]:")
        lines += ["  - " + d for d in details["counter_discrepancies"]]
    lines.append("OK: valid report: %d mutants across %d files"
                 % (details["mutations_total"], details["files"]))
    lines.append("  statuses: %s" % details["status_counts"])
    if verdict == "EXEC_ERRORS":
        for mid in details["errored"]:
            cause, log_line = details["causes"].get(mid, (CAUSE_OTHER, ""))
            lines.append("  ERRORED mutant [cause=%s]: %s" % (cause, mid))
            if log_line:
                lines.append("    log: %s" % log_line)
        for mid in details["timed_out"]:
            lines.append("  TIMED OUT mutant [cause=timeout]: %s" % mid)
        failed, bad = _fail_decided(details, fail_on_errored)
        if failed:
            lines.insert(0, "FAIL: ERRORED/TIMED OUT mutants matching "
                            "--fail-on-errored: %s" % ", ".join(bad))
            return False, verdict, details, lines
        lines.insert(0, "WARN: execution errors present (informational; "
                        "causes: %s)" % details["cause_counts"])
        return True, verdict, details, lines
    return True, verdict, details, lines


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("report", help="path to gremlins -o report JSON")
    ap.add_argument("--fail-on-errored", nargs="?", const="all",
                    default=None, metavar="CAUSES",
                    help="exit 1 when ERRORED/TIMED OUT mutants match; "
                    "bare flag = any cause, or a comma list of "
                    "limit,infra-kill,timeout,other (e.g. 'limit,other')")
    ap.add_argument("--log", help="gremlins run log, used to verify the "
                    "exact no-mutants marker when the report is missing")
    ap.add_argument("--exit-code", default=None, metavar="N",
                    help="gremlins process exit code; a supplied non-zero "
                    "value always fails (GREMLINS_FAILED), even with a "
                    "report on disk; empty or unparsable means unknown "
                    "(asserts nothing; non-zero only matters for the "
                    "missing-report path)")
    ap.add_argument("--json", action="store_true",
                    help="machine-readable verdict JSON to stdout")
    args = ap.parse_args(argv)

    fail_flag = args.fail_on_errored
    if fail_flag == "all":
        fail_flag = True  # bare flag: fail on any cause
    elif fail_flag not in (None, True, False):
        fail_flag = [c.strip() for c in fail_flag.split(",") if c.strip()]

    gremlins_exit = None
    if args.exit_code not in (None, ""):
        try:
            gremlins_exit = int(args.exit_code)
        except ValueError:
            gremlins_exit = None

    ok, verdict, details, lines = guard(
        args.report, fail_on_errored=fail_flag,
        log_path=args.log, gremlins_exit=gremlins_exit)
    if args.json:
        out = {"verdict": verdict, "ok": ok, "details": details,
               "lines": lines}
        print(json.dumps(out))
    else:
        for ln in lines:
            print(ln)
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())

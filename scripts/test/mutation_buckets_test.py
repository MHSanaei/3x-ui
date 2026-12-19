#!/usr/bin/env python3
"""Tests for scripts/mutation_buckets.py: the deterministic plan/check/
exclude contract that replaces the old `generate` (LPT) command.

Run: python3 scripts/test/mutation_buckets_test.py
"""
import contextlib
import importlib.util
import io
import json
import os
import re
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location(
    "mutation_buckets", os.path.join(HERE, "..", "mutation_buckets.py"))
pb = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(pb)

def write_manifest(d, buckets, ge):
    p = os.path.join(d, "manifest.json")
    with open(p, "w", encoding="utf-8") as fh:
        json.dump({"buckets": buckets, "global_exclude": ge}, fh)
    return p


class DriftRegression(unittest.TestCase):
    """Upstream-drift regression, synthetic replacement for the former
    ~1200-line historical fixtures (manifest-before/after.json,
    tree-after.txt of the d839985a incident). The scenario keeps the same
    semantics the fixtures pinned: hints survive verbatim, deleted hints
    and stale exclusions stay diagnostics, new eligible files go to the
    least-loaded bucket in sorted path order (natural-order tie-break),
    the plan is idempotent and order-independent, and the post-drift
    manifest is check-clean.
    """

    BEFORE = {
        "buckets": {
            "service-1": ["a1.go", "a2.go"],
            "service-2": ["b1.go"],
            "service-3": ["c1.go", "gone.go"],
        },
        "global_exclude": ["skip.go", "deletedfile.go"],
    }
    TREE = ["a1.go", "a2.go", "b1.go", "c1.go", "skip.go",
            "n_a.go", "n_b.go", "n_c.go"]
    # counts after hints: s1=2, s2=1, s3=1 (deleted hint not counted);
    # new files in sorted order: n_a -> s2 (tie 1:1, natural order),
    # n_b -> s3, n_c -> s1 (tie 2:2:2, natural order).
    AFTER = {
        "buckets": {
            "service-1": ["a1.go", "a2.go", "n_c.go"],
            "service-2": ["b1.go", "n_a.go"],
            "service-3": ["c1.go", "n_b.go"],
        },
        "global_exclude": ["skip.go", "deletedfile.go"],
    }

    def test_new_files_assigned_deterministically(self):
        res = pb.plan(self.BEFORE, self.TREE)
        self.assertEqual(res["new_files"], ["n_a.go", "n_b.go", "n_c.go"])
        self.assertEqual(res["assignments"], self.AFTER["buckets"])
        self.assertEqual(res["global_exclude"], self.BEFORE["global_exclude"])

    def test_deleted_hint_and_stale_exclusion_are_diagnostics(self):
        res = pb.plan(self.BEFORE, self.TREE)
        self.assertEqual(res["deleted_hints"], ["gone.go"])
        self.assertEqual(res["stale_exclusions"], ["deletedfile.go"])

    def test_hints_untouched(self):
        res = pb.plan(self.BEFORE, self.TREE)
        for bname, files in self.BEFORE["buckets"].items():
            got = res["assignments"][bname]
            alive = [f for f in files if f in self.TREE]
            for f in alive:  # every surviving hint: same bucket
                self.assertIn(f, got)
            # surviving hints keep their relative order at the head of
            # the list; the deleted hint (gone.go) is dropped entirely
            self.assertEqual(got[:len(alive)], alive)
            self.assertNotIn("gone.go", got)

    def test_idempotent_on_fixed_manifest(self):
        res = pb.plan(self.AFTER, self.TREE)
        self.assertEqual(res["new_files"], [])
        self.assertEqual(res["assignments"], self.AFTER["buckets"])

    def test_deterministic_regardless_of_tree_order(self):
        a = pb.plan(self.BEFORE, self.TREE)
        b = pb.plan(self.BEFORE, list(reversed(self.TREE)))
        self.assertEqual(json.dumps(a, sort_keys=True),
                         json.dumps(b, sort_keys=True))

    def test_fixed_manifest_check_ok(self):
        ok, report = pb.check(self.AFTER, self.TREE)
        self.assertTrue(ok, report)
        self.assertEqual(report[0],
                         "OK: 7 owned + 1 excluded = 8 tree files")


class Additions(unittest.TestCase):
    def _base(self):
        return {
            "buckets": {
                "service-1": ["a_root.go"],
                "service-2": ["s2/x.go", "s2/y.go"],
                "service-10": ["s10/x.go", "s10/y.go", "s10/z.go"],
            },
            "global_exclude": ["server.go"],
        }

    def test_tie_break_natural_order(self):
        # Counts: s1=1, s2=2, s10=3.
        # new_one -> s1 (least count). Now s1=2 ties s2 -> natural order
        # keeps s1 for new_two. Then s2=2 is the least -> new_three -> s2.
        tree = ["a_root.go", "s2/x.go", "s2/y.go", "s10/x.go", "s10/y.go",
                "s10/z.go", "server.go", "new_three.go", "new_two.go",
                "new_one.go"]
        res = pb.plan(self._base(), tree)
        self.assertEqual(res["new_files"],
                         ["new_one.go", "new_three.go", "new_two.go"])
        # processing order: new_one -> s1 (count 1); new_three -> s1 (tie
        # s1=2 / s2=2, natural order); new_two -> s2 (s2=2 now the least).
        self.assertIn("new_one.go", res["assignments"]["service-1"])
        self.assertIn("new_three.go", res["assignments"]["service-1"])
        self.assertIn("new_two.go", res["assignments"]["service-2"])
        self.assertNotIn("new_two.go", res["assignments"]["service-10"])

    def test_tie_break_natural_not_lexicographic(self):
        # Tie between service-9 and service-10: natural order must pick
        # service-9; plain lexicographic would pick service-10 first.
        m = {"buckets": {"service-9": ["x.go"], "service-10": ["y.go"]},
             "global_exclude": []}
        res = pb.plan(m, ["x.go", "y.go", "fresh.go"])
        self.assertIn("fresh.go", res["assignments"]["service-9"])

    def test_tiebreak_stability_shuffled_inputs(self):
        # Determinism under arbitrary tree input order: several shuffles
        # (fixed seeds) of the same file list must yield identical plans,
        # and the new-file assignment must follow least-load + natural
        # tie-break regardless of the order files were listed in.
        import random
        import json as _json
        m = {
            "buckets": {
                "service-1": ["a_root.go"],
                "service-2": ["s2/x.go", "s2/y.go"],
                "service-10": ["s10/x.go", "s10/y.go", "s10/z.go"],
            },
            "global_exclude": ["server.go"],
        }
        tree = ["a_root.go", "s2/x.go", "s2/y.go", "s10/x.go", "s10/y.go",
                "s10/z.go", "server.go", "n1.go", "n2.go", "n3.go", "n4.go"]
        ref = _json.dumps(pb.plan(m, sorted(tree)), sort_keys=True)
        for seed in range(7):
            shuffled = list(tree)
            random.Random(seed).shuffle(shuffled)
            got = _json.dumps(pb.plan(m, shuffled), sort_keys=True)
            self.assertEqual(got, ref,
                             "plan differs on input order seed=%d" % seed)
        # and the distribution itself is the natural-order tie-break chain
        res = pb.plan(m, tree)
        self.assertEqual(res["new_files"], ["n1.go", "n2.go", "n3.go", "n4.go"])
        self.assertIn("n1.go", res["assignments"]["service-1"])   # count 1
        self.assertIn("n2.go", res["assignments"]["service-1"])   # tie 2:2 s1/s2 -> natural
        self.assertIn("n3.go", res["assignments"]["service-2"])   # count 2
        self.assertIn("n4.go", res["assignments"]["service-1"])   # tie 3:3:3 all -> natural s1
        self.assertEqual(res["assignments"]["service-10"],
                         ["s10/x.go", "s10/y.go", "s10/z.go"])

    def test_least_load_is_count_not_weight(self):
        # counts only; service-9 with 41 tiny files beats service-1 with 1
        buckets = {"service-1": ["big.go"], "service-9": ["t%d.go" % i for i in range(41)]}
        tree = ["big.go"] + ["t%d.go" % i for i in range(41)] + ["fresh.go"]
        res = pb.plan({"buckets": buckets, "global_exclude": []}, tree)
        self.assertIn("fresh.go", res["assignments"]["service-1"])

    def test_nested_path_preserved(self):
        buckets = {"service-1": ["a.go"]}
        tree = ["a.go", "tgbot/deep/nested/new_file.go"]
        res = pb.plan({"buckets": buckets, "global_exclude": []}, tree)
        self.assertEqual(res["assignments"]["service-1"],
                         ["a.go", "tgbot/deep/nested/new_file.go"])


class Deletions(unittest.TestCase):
    def test_deleted_hint_is_diagnostic_only(self):
        buckets = {"service-1": ["gone_file.go", "kept.go"]}
        tree = ["kept.go"]
        res = pb.plan({"buckets": buckets, "global_exclude": []}, tree)
        self.assertEqual(res["deleted_hints"], ["gone_file.go"])
        self.assertEqual(res["assignments"], {"service-1": ["kept.go"]})

    def test_check_survives_deleted_hint(self):
        buckets = {"service-1": ["gone.go", "kept.go"]}
        ok, report = pb.check({"buckets": buckets, "global_exclude": []},
                              ["kept.go"])
        self.assertTrue(ok)
        self.assertTrue(any("deleted hint: gone.go" in r for r in report))

    def test_check_strict_fails_on_deleted_hint(self):
        buckets = {"service-1": ["gone.go", "kept.go"]}
        ok, _ = pb.check({"buckets": buckets, "global_exclude": []},
                         ["kept.go"], strict=True)
        self.assertFalse(ok)


class HardErrors(unittest.TestCase):
    def test_duplicate_ownership(self):
        m = {"buckets": {"service-1": ["a.go"], "service-2": ["a.go"]},
             "global_exclude": []}
        with self.assertRaisesRegex(ValueError, "duplicate ownership"):
            pb.plan(m, ["a.go"])

    def test_bucket_exclusion_overlap(self):
        m = {"buckets": {"service-1": ["a.go"]},
             "global_exclude": ["a.go", "b.go"]}
        with self.assertRaisesRegex(ValueError, "overlap"):
            pb.plan(m, ["a.go", "b.go"])

    def test_check_missing_owner_fails(self):
        m = {"buckets": {"service-1": ["a.go"]}, "global_exclude": []}
        ok, report = pb.check(m, ["a.go", "unowned.go"])
        self.assertFalse(ok)
        self.assertTrue(any("missing owner" in r for r in report))

    def test_plan_cannot_miss_owner(self):
        m = {"buckets": {"service-1": ["a.go"]}, "global_exclude": []}
        res = pb.plan(m, ["a.go", "b.go", "c/d.go"])
        covered = set(f for v in res["assignments"].values() for f in v) \
            | set(res["global_exclude"])
        self.assertEqual(covered, {"a.go", "b.go", "c/d.go"})


class Exclusions(unittest.TestCase):
    def test_new_file_never_auto_excluded(self):
        m = {"buckets": {"service-1": ["a.go"]}, "global_exclude": ["srv.go"]}
        res = pb.plan(m, ["a.go", "srv.go", "new.go"])
        self.assertEqual(res["global_exclude"], ["srv.go"])
        self.assertIn("new.go", res["assignments"]["service-1"])

    def test_stale_exclusion_diagnostic(self):
        m = {"buckets": {"service-1": ["a.go"]}, "global_exclude": ["gone.go"]}
        res = pb.plan(m, ["a.go"])
        self.assertEqual(res["stale_exclusions"], ["gone.go"])

    def test_exclude_regex_anchored_and_complete(self):
        m = {"buckets": {"service-1": ["a.go", "tgbot/in.go"],
                         "service-2": ["b.go", "my_client.go"]},
             "global_exclude": ["srv.go"]}
        tree = ["a.go", "b.go", "my_client.go", "srv.go", "tgbot/in.go",
                "client.go"]
        res = pb.plan(m, tree)
        # client.go is NEW -> planned into service-1 (tie 2:2, natural order)
        self.assertIn("client.go", res["assignments"]["service-1"])
        rx1 = pb.build_exclude_regex(res["assignments"],
                                     res["global_exclude"], tree, "service-1")
        # mirror of the fork's exclude command: everything NOT owned by the
        # bucket is in the regex, INCLUDING global exclusions
        self.assertEqual(rx1, "^(b\\.go|my_client\\.go|srv\\.go)$")
        rx2 = pb.build_exclude_regex(res["assignments"],
                                     res["global_exclude"], tree, "service-2")
        self.assertEqual(rx2,
                         "^(a\\.go|client\\.go|srv\\.go|tgbot/in\\.go)$")
        # exact-name semantics at regex level: my_client.go is excluded for
        # service-1 but owned (never excluded) for service-2; client.go is
        # the reverse. Anchors must not leak basename matches.
        self.assertIsNone(re.search(rx1, "client.go"))
        self.assertIsNotNone(re.search(rx1, "my_client.go"))
        self.assertIsNone(re.search(rx2, "my_client.go"))
        self.assertIsNotNone(re.search(rx2, "client.go"))
        # a.go/tgbot belong to service-1: excluded from service-2's scope,
        # never excluded from service-1's
        self.assertIsNotNone(re.search(rx2, "a.go"))
        self.assertIsNone(re.search(rx1, "a.go"))
        self.assertIsNone(re.search(rx1, "tgbot/in.go"))
        # raw-manifest (old scheme) regex: the planner-unknown client.go is
        # excluded from NOTHING -> mutated by every bucket (drift mechanism)
        rxm1 = pb.manifest_exclude_regex(m, "service-1")
        self.assertEqual(rxm1, "^(b\\.go|my_client\\.go|srv\\.go)$")
        self.assertIsNone(re.search(rxm1, "client.go"))

    def test_scan_tree_skips_tests_and_testdata(self):
        with tempfile.TemporaryDirectory() as d:
            os.makedirs(os.path.join(d, "testdata"))
            os.makedirs(os.path.join(d, "tgbot"))
            open(os.path.join(d, "a.go"), "w").close()
            open(os.path.join(d, "a_test.go"), "w").close()
            open(os.path.join(d, "testdata", "b.go"), "w").close()
            open(os.path.join(d, "tgbot", "c.go"), "w").close()
            self.assertEqual(pb.scan_tree(d), ["a.go", "tgbot/c.go"])


class PlannedRegexSetInvariants(unittest.TestCase):
    """End-to-end invariants of the planned -E regex SET, formerly checked
    by the (now removed) scan_manifest_regexes.py in --planned mode. In
    planned mode these hold by construction of plan() + build_exclude_regex
    (alternatives are re.escape()d tree paths; the exclusion set is
    tree - owned); the test pins the construction so a refactor cannot
    silently break the gremlins -E contract:

      - every alternative is exactly re.escape() of a tree path (no
        unescaped metacharacters, no silent no-op alternative);
      - no alternative matches more than one tree file (no over-match);
      - ownership: each tree file is excluded by exactly N-1 of the N
        bucket regexes, a global exclusion by all N — i.e. it is mutated
        by exactly one bucket or by none.
    """

    BUCKETS = {
        "service-1": ["a.go", "sub/in.go"],
        "service-2": ["b.go"],
        "service-10": ["c.go", "d.go", "sub/other.go"],
    }
    GE = ["x.go"]
    TREE = ["a.go", "b.go", "c.go", "d.go", "sub/in.go", "sub/other.go",
            "x.go"]

    def _regexes(self):
        res = pb.plan({"buckets": self.BUCKETS,
                       "global_exclude": self.GE}, self.TREE)
        return {b: pb.build_exclude_regex(res["assignments"],
                                          res["global_exclude"],
                                          self.TREE, b)
                for b in sorted(self.BUCKETS, key=pb.natural_key)}

    def test_alternatives_are_escaped_tree_paths(self):
        for bname, rx in self._regexes().items():
            for alt in rx[2:-2].split("|"):
                lit = re.sub(r"\\(.)", r"\1", alt)
                self.assertEqual(re.escape(lit), alt,
                                 "%s: unescaped alternative %r" % (bname, alt))
                self.assertIn(lit, self.TREE,
                              "%s: no-op alternative %r" % (bname, alt))

    def test_no_over_match(self):
        for bname, rx in self._regexes().items():
            for alt in rx[2:-2].split("|"):
                hits = [f for f in self.TREE if re.fullmatch(alt, f)]
                self.assertLessEqual(len(hits), 1,
                                     "%s: %r matches %s" % (bname, alt, hits))

    def test_every_file_excluded_by_exactly_n_minus_one_or_n(self):
        regexes = self._regexes()
        n = len(regexes)
        ge = set(self.GE)
        for f in self.TREE:
            n_excl = sum(1 for rx in regexes.values()
                         if re.fullmatch(rx[2:-2], f))
            expected = n if f in ge else n - 1
            self.assertEqual(
                n_excl, expected,
                "%s: excluded by %d buckets, expected %d" % (f, n_excl,
                                                             expected))


class CheckBucketRange(unittest.TestCase):
    """Variant-B matrix safety: --expect-buckets N pins the manifest to the
    fixed service-1..N range, so a manifest that grows a thirteenth bucket
    fails the check step loudly instead of silently running only twelve."""

    def test_exact_range_passes(self):
        m = {"buckets": {"service-%d" % i: ["f%d.go" % i]
                         for i in range(1, 13)},
             "global_exclude": []}
        tree = ["f%d.go" % i for i in range(1, 13)]
        ok, report = pb.check(m, tree, expect_buckets=12)
        self.assertTrue(ok)
        self.assertTrue(report[0].startswith("OK:"))

    def test_extra_bucket_fails_loudly(self):
        m = {"buckets": dict(
                 {"service-%d" % i: ["f%d.go" % i]
                  for i in range(1, 13)},
                 **{"service-13": ["new.go"]}),
             "global_exclude": []}
        tree = ["f%d.go" % i for i in range(1, 13)] + ["new.go"]
        ok, report = pb.check(m, tree, expect_buckets=12)
        self.assertFalse(ok)
        self.assertIn("service-13", report[0])

    def test_missing_bucket_fails_loudly(self):
        m = {"buckets": {"service-%d" % i: ["f%d.go" % i]
                         for i in range(1, 12)},
             "global_exclude": []}
        tree = ["f%d.go" % i for i in range(1, 12)]
        ok, report = pb.check(m, tree, expect_buckets=12)
        self.assertFalse(ok)


class ExcludeBucketValidation(unittest.TestCase):
    """Review of PR #7551, finding 3 (LOW): an unknown bucket name must
    fail loudly instead of silently returning a regex that excludes every
    tree file — with -E excluding everything, gremlins would run an empty
    scope and the job would be green while testing nothing.

    The workflow calls exclude via EXCLUDE="$(...)" command substitution:
    the CLI must exit non-zero on an unknown bucket so the assignment (and
    the step) fails, per GitHub Actions' default `bash -e`.
    """

    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.tree = ["a.go", "b.go", "c.go", "x.go"]
        self.buckets = {"service-1": ["a.go"],
                        "service-2": ["b.go", "c.go"]}
        self.ge = ["x.go"]
        tp = os.path.join(self.d, "tree.txt")
        with open(tp, "w", encoding="utf-8") as fh:
            fh.write("\n".join(self.tree) + "\n")
        self.tree_path = tp
        self.manifest_path = write_manifest(self.d, self.buckets, self.ge)

    def _plan(self):
        return pb.plan({"buckets": self.buckets,
                        "global_exclude": self.ge}, self.tree)

    def test_build_exclude_regex_valid_bucket(self):
        res = self._plan()
        rx = pb.build_exclude_regex(res["assignments"], res["global_exclude"],
                                    self.tree, "service-1")
        self.assertEqual(rx, r"^(b\.go|c\.go|x\.go)$")

    def test_build_exclude_regex_unknown_bucket_raises(self):
        res = self._plan()
        with self.assertRaises(ValueError) as ctx:
            pb.build_exclude_regex(res["assignments"], res["global_exclude"],
                                   self.tree, "service-13")
        self.assertIn("service-13", str(ctx.exception))

    def _cli(self, *argv):
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            rc = pb.main(list(argv))
        return rc, err.getvalue()

    def test_cli_unknown_bucket_planned_fails(self):
        rc, err = self._cli("exclude", self.manifest_path, self.tree_path,
                            "service-13", "--planned")
        self.assertEqual(rc, 1)
        self.assertIn("unknown bucket 'service-13'", err)

    def test_cli_unknown_bucket_manifest_mode_fails(self):
        rc, err = self._cli("exclude", self.manifest_path, self.tree_path,
                            "service-13")
        self.assertEqual(rc, 1)
        self.assertIn("unknown bucket 'service-13'", err)

    def test_cli_valid_bucket_planned_prints_exact_regex(self):
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            rc = pb.main(["exclude", self.manifest_path, self.tree_path,
                          "service-1", "--planned"])
        self.assertEqual(rc, 0)
        rx = buf.getvalue().strip()
        lits = {re.sub(r"\\(.)", r"\1", a) for a in rx[2:-2].split("|")}
        # everything NOT owned by service-1, nothing else: the bucket's own
        # file is mutated, an unknown bucket could never produce this shape
        self.assertEqual(lits, {"b.go", "c.go", "x.go"})


class KnownButEmptyBucketRawMode(unittest.TestCase):
    """Task 1.3: a bucket that EXISTS in the manifest but owns zero files
    must fail loudly in raw mode. The raw regex excludes only the OTHER
    buckets' files, so an empty bucket would leave every unowned tree file
    in scope while the job stays green. Planned mode is protected by
    construction (an empty bucket never enters assignments, so
    build_exclude_regex raises); this restores the same guard for the
    raw manifest path.
    """

    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.tree = ["a.go", "b.go"]
        tp = os.path.join(self.d, "tree.txt")
        with open(tp, "w", encoding="utf-8") as fh:
            fh.write("\n".join(self.tree) + "\n")
        self.tree_path = tp
        # service-1 is KNOWN but EMPTY; service-2 is populated
        self.manifest_path = write_manifest(
            self.d, {"service-1": [], "service-2": ["b.go"]}, [])

    def _cli(self, *argv):
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            rc = pb.main(list(argv))
        return rc, err.getvalue()

    def test_raw_cli_known_empty_bucket_fails(self):
        rc, err = self._cli("exclude", self.manifest_path, self.tree_path,
                            "service-1")
        self.assertEqual(rc, 1)
        self.assertIn("known-but-empty bucket 'service-1'", err)
        self.assertIn("FATAL", err)

    def test_raw_builder_known_empty_bucket_raises(self):
        with self.assertRaises(ValueError) as ctx:
            pb.manifest_exclude_regex(
                {"buckets": {"service-1": [], "service-2": ["b.go"]},
                 "global_exclude": []}, "service-1")
        self.assertIn("known-but-empty bucket", str(ctx.exception))

    def test_populated_bucket_regex_unchanged(self):
        # the populated buckets must keep the exact same raw regexes as
        # before the guard, even in a manifest that contains an empty
        # bucket: service-2 excludes only the OTHER buckets' files
        m = {"buckets": {"service-1": [], "service-2": ["b.go"],
                         "service-3": ["a.go"]},
             "global_exclude": []}
        self.assertEqual(pb.manifest_exclude_regex(m, "service-2"),
                         "^(a\\.go)$")
        self.assertEqual(pb.manifest_exclude_regex(m, "service-3"),
                         "^(b\\.go)$")

    def test_unknown_bucket_behavior_unchanged(self):
        with self.assertRaises(ValueError) as ctx:
            pb.manifest_exclude_regex(
                {"buckets": {"service-1": [], "service-2": ["b.go"]},
                 "global_exclude": []}, "service-13")
        self.assertIn("unknown bucket service-13", str(ctx.exception))
        rc, err = self._cli("exclude", self.manifest_path, self.tree_path,
                            "service-13")
        self.assertEqual(rc, 1)
        self.assertIn("unknown bucket 'service-13'", err)


if __name__ == "__main__":
    unittest.main(verbosity=2)

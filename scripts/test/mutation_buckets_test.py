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

FIXTURES = os.path.join(HERE, "fixtures")


def write_manifest(d, buckets, ge):
    p = os.path.join(d, "manifest.json")
    with open(p, "w", encoding="utf-8") as fh:
        json.dump({"buckets": buckets, "global_exclude": ge}, fh)
    return p


class GoldenFixture(unittest.TestCase):
    """Real incident: fork main d0cc24b7 manifest (205 hints) against the
    synced tree (213 files, 3 new). The planner must reproduce the published
    fix d839985a exactly (buckets-fixed.json)."""

    def setUp(self):
        if not os.path.exists(FIXTURES + "/manifest-before.json"):
            self.skipTest("fixture manifest-before.json missing")
        with open(FIXTURES + "/manifest-before.json", encoding="utf-8") as fh:
            self.manifest_before = json.load(fh)
        with open(FIXTURES + "/tree-after.txt", encoding="utf-8") as fh:
            self.tree = [ln.strip() for ln in fh if ln.strip()]
        with open(FIXTURES + "/manifest-after.json", encoding="utf-8") as fh:
            self.expected = json.load(fh)
        self.assertEqual(len(self.tree), 213)

    def test_reproduces_published_fix(self):
        res = pb.plan(self.manifest_before, self.tree)
        self.assertEqual(res["new_files"],
                         ["inbound_tag.go", "node_status_pb.go",
                          "xray_readiness.go"])
        got = {b: sorted(v) for b, v in res["assignments"].items()}
        exp = {b: sorted(v) for b, v in self.expected["buckets"].items()}
        self.assertEqual(got, exp)
        self.assertEqual(res["global_exclude"], self.expected["global_exclude"])

    def test_hints_untouched(self):
        res = pb.plan(self.manifest_before, self.tree)
        for bname, files in self.manifest_before["buckets"].items():
            got = res["assignments"][bname]
            for f in files:  # every hint still present, same bucket
                self.assertIn(f, got)
            # hints keep their relative order at the head of the list
            self.assertEqual(got[:len(files)], files)

    def test_idempotent_on_fixed_manifest(self):
        res = pb.plan(self.expected, self.tree)
        self.assertEqual(res["new_files"], [])
        got = {b: sorted(v) for b, v in res["assignments"].items()}
        exp = {b: sorted(v) for b, v in self.expected["buckets"].items()}
        self.assertEqual(got, exp)

    def test_deterministic(self):
        a = pb.plan(self.manifest_before, self.tree)
        b = pb.plan(self.manifest_before, list(reversed(self.tree)))
        self.assertEqual(json.dumps(a, sort_keys=True),
                         json.dumps(b, sort_keys=True))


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
        import re as _re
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
        self.assertIsNone(_re.search(rx1, "client.go"))
        self.assertIsNotNone(_re.search(rx1, "my_client.go"))
        self.assertIsNone(_re.search(rx2, "my_client.go"))
        self.assertIsNotNone(_re.search(rx2, "client.go"))
        # a.go/tgbot belong to service-1: excluded from service-2's scope,
        # never excluded from service-1's
        self.assertIsNotNone(_re.search(rx2, "a.go"))
        self.assertIsNone(_re.search(rx1, "a.go"))
        self.assertIsNone(_re.search(rx1, "tgbot/in.go"))
        # raw-manifest (old scheme) regex: the planner-unknown client.go is
        # excluded from NOTHING -> mutated by every bucket (drift mechanism)
        rxm1 = pb.manifest_exclude_regex(m, "service-1")
        self.assertEqual(rxm1, "^(b\\.go|my_client\\.go|srv\\.go)$")
        self.assertIsNone(_re.search(rxm1, "client.go"))

    def test_scan_tree_skips_tests_and_testdata(self):
        with tempfile.TemporaryDirectory() as d:
            os.makedirs(os.path.join(d, "testdata"))
            os.makedirs(os.path.join(d, "tgbot"))
            open(os.path.join(d, "a.go"), "w").close()
            open(os.path.join(d, "a_test.go"), "w").close()
            open(os.path.join(d, "testdata", "b.go"), "w").close()
            open(os.path.join(d, "tgbot", "c.go"), "w").close()
            self.assertEqual(pb.scan_tree(d), ["a.go", "tgbot/c.go"])


class ManifestFixtureConsistency(unittest.TestCase):
    """The published d839985a manifest must be check-clean on the tree
    it was generated for (no drift left behind)."""

    def test_fixed_manifest_check_ok(self):
        if not os.path.exists(FIXTURES + "/manifest-after.json"):
            self.skipTest("fixture manifest-after.json missing")
        with open(FIXTURES + "/manifest-after.json", encoding="utf-8") as fh:
            m = json.load(fh)
        with open(FIXTURES + "/tree-after.txt", encoding="utf-8") as fh:
            tree = [ln.strip() for ln in fh if ln.strip()]
        ok, report = pb.check(m, tree)
        self.assertTrue(ok, report)
        self.assertEqual(report[0],
                         "OK: 208 owned + 5 excluded = 213 tree files")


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


if __name__ == "__main__":
    unittest.main(verbosity=2)

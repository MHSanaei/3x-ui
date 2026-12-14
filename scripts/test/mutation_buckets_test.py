#!/usr/bin/env python3
"""Tests for scripts/mutation_buckets.py: which buckets does mutation.yml actually run?

Run: python3 scripts/test/mutation_buckets_test.py
"""
import importlib.util
import json
import os
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("mutation_buckets", os.path.join(HERE, "..", "mutation_buckets.py"))
mb = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mb)

MATRIX = """\
jobs:
  gremlins:
    strategy:
      matrix:
        include:
          - name: sub
            path: ./internal/sub/
          - { name: service-1, path: ./internal/web/service/, bucket: service-1, timeout: 300 }
          - { name: service-2, path: ./internal/web/service/, bucket: 'service-2', timeout: 300 } # trailing
          # - { name: service-3, path: ./internal/web/service/, bucket: service-3, timeout: 300 }
          - name: service-4
            bucket: "service-4"
"""
EXPECTED = {"service-1", "service-2", "service-4"}


try:
    import yaml  # noqa: F401
    HAVE_YAML = True
except ImportError:
    HAVE_YAML = False

SUFFIXED = """\
          - { name: a, bucket: service-1-disabled, timeout: 1 }
          - { name: b, bucket: service-10, timeout: 1 }
          - { name: c, bucket: service-2 }
          - { name: d, bucket: 'service-3', timeout: 1 }
          - { name: e, bucket: "service-4-x" }
"""


class FallbackScan(unittest.TestCase):
    """The PyYAML-free path: always runs, with or without PyYAML installed."""

    def test_flow_quoted_and_block_entries_found_commented_job_ignored(self):
        # The old fallback matched only a line that consisted of `bucket: ...` alone, so it
        # returned an empty set for flow entries.
        self.assertEqual(mb.workflow_buckets(MATRIX, use_yaml=False), EXPECTED)

    def test_whole_value_only(self):
        # service-1-disabled must not count as service-1, service-10 must stay service-10.
        self.assertEqual(
            mb.workflow_buckets(SUFFIXED, use_yaml=False), {"service-10", "service-2", "service-3"}
        )

    def test_repo_workflow_matches_manifest(self):
        want = set(mb.load()["buckets"])
        self.assertTrue(want)
        self.assertEqual(mb.workflow_buckets(use_yaml=False), want)

    def test_disabled_job_is_not_counted(self):
        with open(mb.WORKFLOW) as fh:
            off = fh.read().replace("bucket: service-1,", "bucket: x1,")
        self.assertNotIn("service-1", mb.workflow_buckets(off, use_yaml=False))
        self.assertIn("service-1", mb.load()["buckets"])


@unittest.skipUnless(HAVE_YAML, "PyYAML not installed")
class YamlParse(unittest.TestCase):
    def test_same_answers_as_the_scan(self):
        self.assertEqual(mb.workflow_buckets(MATRIX, use_yaml=True), EXPECTED)
        self.assertEqual(mb.workflow_buckets(use_yaml=True), set(mb.load()["buckets"]))


if __name__ == "__main__":
    unittest.main()

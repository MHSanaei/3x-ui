#!/usr/bin/env python3
"""Scan the exclusion regexes generated from the checked-in manifest for
the e5a-class traps discovered by the -E oracle of the test round:

  - silent no-op: an alternative that matches ZERO files of the tree
    (anchored basename-only pattern, stale path);
  - over-match: an alternative that matches more than one file;
  - escaping violation: an alternative that is not exactly re.escape() of
    its literal (unescaped regex metacharacter);
  - ownership: every production tree file must be excluded by exactly
    N-1 of the N bucket regexes (owned by exactly one bucket) or by all N
    (global exclusion). Anything else is a drift bug.

Prints a per-bucket TSV and a global verdict; exit code 0 only on PASS.
Run: python3 scripts/scan_manifest_regexes.py [--manifest PATH] [--tree DIR]
  --planned  build the regexes from the PLANNER output (plan-then-scan)
             instead of the raw manifest. This is the CI mode: with fresh
             upstream files the planner owns them before the scan, so drift
             does not fail the nightly (the planner assigns; the old-
             scheme scan would report the new file as unowned and fail).
"""

import argparse
import json
import re
import sys

import mutation_buckets as mb  # sibling module in scripts/


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--manifest", default=".github/mutation/service-buckets.json")
    ap.add_argument("--tree", default="./internal/web/service/")
    ap.add_argument("--planned", action="store_true",
                    help="scan regexes built from the planner output "
                    "(plan-then-scan) instead of the raw manifest")
    args = ap.parse_args(argv)

    with open(args.manifest, encoding="utf-8") as fh:
        manifest = json.load(fh)
    tree = mb.load_tree(args.tree)

    bucket_names = sorted(manifest["buckets"], key=mb.natural_key)
    if args.planned:
        try:
            res = mb.plan(manifest, tree)
        except ValueError as exc:
            print("FATAL: %s" % exc)
            return 1
        regexes = {
            b: mb.build_exclude_regex(res["assignments"],
                                      res["global_exclude"], tree, b)
            for b in bucket_names
        }
    else:
        regexes = {b: mb.manifest_exclude_regex(manifest, b)
                   for b in bucket_names}

    ge = set(manifest["global_exclude"])
    n_buckets = len(manifest["buckets"])
    owner_count = {f: 0 for f in tree}
    noops, overmatch, escapes = [], [], []
    print("bucket\talternatives\towned(tree)\tno-ops\tescape-violations")
    for bname in bucket_names:
        rx = regexes[bname]
        alts = rx[2:-2].split("|")
        b_noop, b_escape = [], []
        for alt in alts:
            lit = re.sub(r"\\(.)", r"\1", alt)
            if re.escape(lit) != alt:
                b_escape.append(alt)
            full = re.compile("^(%s)$" % alt)
            hits = [f for f in tree if full.match(f)]
            if len(hits) == 0:
                b_noop.append(alt)
            elif len(hits) > 1:
                overmatch.append((bname, alt, hits[:4]))
            for f in hits:
                owner_count[f] += 1
        owned = len(tree) - len(b_noop)
        print("%s\t%d\t%d\t%d\t%d" % (bname, len(alts), owned, len(b_noop),
                                      len(b_escape)))
        noops += [(bname, a) for a in b_noop]
        escapes += [(bname, a) for a in b_escape]

    ge_ok = all(owner_count[f] == n_buckets for f in ge)
    owned_ok = all(owner_count[f] == n_buckets - 1
                   for f in tree if f not in ge)
    print("\nglobal_exclude excluded by all %d buckets: %s"
          % (n_buckets, ge_ok))
    print("every other file owned by exactly one bucket: %s" % owned_ok)
    print("silent no-ops:", noops if noops else "none")
    print("over-match alternatives:", overmatch if overmatch else "none")
    print("escape violations:", escapes if escapes else "none")
    verdict = (not noops) and (not overmatch) and (not escapes) \
        and ge_ok and owned_ok
    print("VERDICT:", "PASS" if verdict else "FAIL")
    return 0 if verdict else 1


if __name__ == "__main__":
    sys.exit(main())

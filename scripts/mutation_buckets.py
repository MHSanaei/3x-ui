#!/usr/bin/env python3
"""Deterministic service-bucket planner for the mutation workflow.

Existing hints stay in their bucket, deleted hints and stale exclusions are
diagnostics, and new tree files are assigned one at a time to the least-loaded
bucket (natural bucket-name order breaks ties). exclude prints the anchored
gremlins -E regex excluding every tree file not owned by a bucket.
Usage:
  mutation_buckets.py plan <manifest.json> <tree> [--expect-buckets N]
  mutation_buckets.py exclude <manifest.json> <tree> <bucket> [--expect-buckets N]
Exit codes: 0 ok, 1 error, 2 usage.
"""
import argparse
import json
import os
import re
import sys

SKIP_DIRS = {"testdata", "vendor", "node_modules", ".git"}


def scan_tree(root):
    out = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = [d for d in dirnames if d not in SKIP_DIRS]
        for fn in filenames:
            if fn.endswith(".go") and not fn.endswith("_test.go"):
                out.append(os.path.relpath(os.path.join(dirpath, fn), root)
                           .replace(os.sep, "/"))
    return sorted(out)


def load_tree(source):
    if os.path.isdir(source):
        return scan_tree(source)
    with open(source, encoding="utf-8") as fh:
        return sorted(line.strip().replace("\\", "/")
                      for line in fh if line.strip())


def natural_key(name):
    return tuple((int(t) if t.isdigit() else t)
                 for t in re.split(r"(\d+)", name))


def plan(manifest, tree_files, expect_buckets=None):
    """Return the deterministic plan; raise ValueError on hard errors."""
    buckets = manifest["buckets"]
    ge = list(manifest["global_exclude"])
    tree = set(tree_files)
    if expect_buckets is not None:
        expected = {"service-%d" % i for i in range(1, expect_buckets + 1)}
        if set(buckets) != expected:
            raise ValueError(
                "bucket names %s do not match the fixed matrix range service-1..%d"
                % (", ".join(sorted(buckets, key=natural_key)), expect_buckets))
    seen = {}
    for bname, files in buckets.items():
        for f in files:
            if f in seen:
                raise ValueError("duplicate ownership: %r owned by %r and %r"
                                 % (f, seen[f], bname))
            seen[f] = bname
    overlap = sorted(set(seen) & set(ge))
    if overlap:
        raise ValueError("bucket/global_exclude overlap: %s" % ", ".join(overlap))
    assignments, deleted_hints = {}, []
    for bname, files in buckets.items():
        kept = [f for f in files if f in tree]
        deleted_hints.extend(f for f in files if f not in tree)
        if kept:
            assignments[bname] = list(kept)
    stale_exclusions = [f for f in ge if f not in tree]
    owned = {f for files in assignments.values() for f in files}
    new_files = sorted(tree - owned - set(ge))
    counts = {b: len(assignments.get(b, [])) for b in buckets}
    order = sorted(buckets, key=natural_key)
    for f in new_files:
        target = min(order, key=lambda b: (counts[b],))
        assignments.setdefault(target, []).append(f)
        counts[target] += 1
    covered = ({f for files in assignments.values() for f in files}
               | (set(ge) - set(stale_exclusions)))
    for label, bad in (("missing owner after planning", sorted(tree - covered)),
                       ("extra path not in tree", sorted(covered - tree))):
        if bad:
            raise ValueError("%s: %s" % (label, ", ".join(bad)))
    return {"assignments": assignments, "global_exclude": ge,
            "new_files": new_files, "deleted_hints": deleted_hints,
            "stale_exclusions": stale_exclusions}


def build_exclude_regex(manifest, assignments, tree_files, bucket):
    """Anchored -E regex excluding every tree file not owned by bucket."""
    if bucket not in manifest["buckets"]:
        raise ValueError(
            "unknown bucket %r; manifest buckets: %s"
            % (bucket, ", ".join(sorted(manifest["buckets"], key=natural_key))))
    owned = set(assignments.get(bucket, []))
    if not owned and tree_files:
        raise ValueError("bucket %r owns no files in the plan" % bucket)
    excl = sorted(set(tree_files) - owned)
    if not excl:
        if len(manifest["buckets"]) == 1:
            return ""
        raise ValueError("empty exclude regex for %s" % bucket)
    return "^(%s)$" % "|".join(re.escape(p) for p in excl)


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = ap.add_subparsers(dest="cmd", required=True)

    def add_common(p):
        p.add_argument("manifest")
        p.add_argument("tree", help="tree dir or path-list txt file")
        p.add_argument("--expect-buckets", type=int, default=None,
                       metavar="N", help="require buckets service-1..N")

    add_common(sub.add_parser("plan"))
    exc = sub.add_parser("exclude")
    add_common(exc)
    exc.add_argument("bucket")
    args = ap.parse_args(argv)
    with open(args.manifest, encoding="utf-8") as fh:
        manifest = json.load(fh)
    tree = load_tree(args.tree)
    if args.cmd == "plan":
        try:
            res = plan(manifest, tree, expect_buckets=args.expect_buckets)
        except ValueError as error:
            print("FATAL: %s" % error, file=sys.stderr)
            return 1
        res.update(deterministic=True, tree_files=len(tree))
        print(json.dumps(res, indent=1, sort_keys=False))
        for bname in sorted(res["assignments"], key=natural_key):
            for f in res["assignments"][bname]:
                print("plan: %s: %s" % (bname, f), file=sys.stderr)
        for f in res["global_exclude"]:
            print("plan: excluded: %s" % f, file=sys.stderr)
        for f in res["new_files"]:
            print("plan: NEW: %s" % f, file=sys.stderr)
        for f in res["deleted_hints"]:
            print("plan: DIAG deleted hint: %s" % f, file=sys.stderr)
        for f in res["stale_exclusions"]:
            print("plan: DIAG stale exclusion: %s" % f, file=sys.stderr)
        print("plan: %d buckets, %d assigned, %d new, %d deleted hints, "
              "%d stale exclusions"
              % (len(res["assignments"]),
                 sum(len(v) for v in res["assignments"].values()),
                 len(res["new_files"]), len(res["deleted_hints"]),
                 len(res["stale_exclusions"])), file=sys.stderr)
        return 0
    try:
        if args.bucket not in manifest["buckets"]:
            raise ValueError(
                "unknown bucket %r; manifest buckets: %s"
                % (args.bucket,
                   ", ".join(sorted(manifest["buckets"], key=natural_key))))
        res = plan(manifest, tree, expect_buckets=args.expect_buckets)
        print(build_exclude_regex(manifest, res["assignments"], tree,
                                  args.bucket))
    except ValueError as error:
        print("FATAL: %s" % error, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())

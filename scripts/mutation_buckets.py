#!/usr/bin/env python3
"""Service-bucket planner for the mutation workflow (maintainer P1 contract).

Replaces the old `generate` command (LPT re-balancing by mutant weights,
manifest rewrite) with a deterministic plan/check/exclude contract. No
workflow YAML is parsed anywhere.

Implements the assignment contract required by the maintainer review:

1. Existing manifest assignments are hints: every hint whose file still
   exists in the tree keeps its bucket. No re-balancing, ever.
2. Deleted hints (file gone from the tree) are diagnostics only; they never
   fail the run and never enter the final plan.
3. New eligible files (in tree, not excluded, unowned) are assigned to the
   bucket with the lowest current FILE COUNT. New files are processed in
   stable sorted order of the normalized POSIX relative path. Ties are
   broken by the natural order of the bucket name (service-2 < service-10).
4. The five explicit global exclusions are preserved verbatim; a new file is
   never auto-excluded.
5. Hard errors (loud failure): duplicate ownership of a file, overlap of a
   bucket with global_exclude, a file of the tree with no owner after
   planning (check mode), a plan entry not present in the tree (check mode).
6. Union of plan assignments + global exclusions must equal the scanned
   production tree exactly, with no intersection.

Usage:
  mutation_buckets.py plan  <manifest.json> <tree-dir|tree-list.txt> [-o out.json]
  mutation_buckets.py check <manifest.json> <tree-dir|tree-list.txt>
                            [--strict] [--expect-buckets N]
  mutation_buckets.py exclude <manifest.json> <tree-dir|tree-list.txt> <bucket>
                              [--planned]
      (prints the anchored gremlins -E regex that excludes every eligible
       file NOT owned by <bucket>; --planned builds it from the PLANNER
       output so fresh tree files are owned by exactly one bucket, instead
       of the raw manifest, which lets an unknown file be mutated by every
       bucket)

Exit codes: 0 ok, 1 hard error, 2 usage.
"""

import argparse
import json
import os
import re
import sys

SKIP_DIRS = {"testdata", "vendor", "node_modules", ".git"}


def scan_tree(root):
    """Recursively collect production .go files under root.

    Returns sorted list of POSIX relative paths. Skips *_test.go and SKIP_DIRS.
    """
    out = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = [d for d in dirnames if d not in SKIP_DIRS]
        for fn in filenames:
            if fn.endswith(".go") and not fn.endswith("_test.go"):
                rel = os.path.relpath(os.path.join(dirpath, fn), root)
                out.append(rel.replace(os.sep, "/"))
    return sorted(out)


def load_tree(source):
    """Tree from a directory (scan) or a text file (one path per line)."""
    if os.path.isdir(source):
        return scan_tree(source)
    with open(source, encoding="utf-8") as fh:
        return sorted(
            line.strip().replace("\\", "/")
            for line in fh
            if line.strip()
        )


def natural_key(name):
    """Sort key so service-2 < service-10."""
    return tuple(
        (int(tok) if tok.isdigit() else tok)
        for tok in re.split(r"(\d+)", name)
    )


def validate_bucket_names(manifest, expect_buckets):
    """Names must be exactly service-1..N (fixed-index matrix safety).

    Returns an error string or None. Used by both plan and check: with the
    fixed-index matrix a thirteenth bucket must fail loudly instead of
    silently never running.
    """
    if expect_buckets is None:
        return None
    expected = set("service-%d" % i for i in range(1, expect_buckets + 1))
    actual = set(manifest["buckets"])
    if actual != expected:
        return ("bucket names %s do not match the fixed matrix range "
                "service-1..%d"
                % (", ".join(sorted(actual, key=natural_key)),
                   expect_buckets))
    return None


def plan(manifest, tree_files, expect_buckets=None):
    """Compute the deterministic plan per the contract.

    Returns a result dict; raises ValueError on hard errors found in the
    manifest itself (bucket-name/range mismatch, duplicate ownership,
    bucket/exclusion overlap).
    """
    err = validate_bucket_names(manifest, expect_buckets)
    if err:
        raise ValueError(err)
    buckets = manifest["buckets"]
    ge = list(manifest["global_exclude"])
    tree = set(tree_files)

    # --- hard errors in the manifest itself -------------------------------
    seen = {}
    for bname, files in buckets.items():
        for f in files:
            if f in seen:
                raise ValueError(
                    "duplicate ownership: %r owned by %r and %r"
                    % (f, seen[f], bname)
                )
            seen[f] = bname
    overlap = sorted(set(seen) & set(ge))
    if overlap:
        raise ValueError(
            "bucket/global_exclude overlap: %s" % ", ".join(overlap)
        )

    # --- hints vs deleted ---------------------------------------------------
    assignments = {}
    deleted_hints = []
    for bname, files in buckets.items():
        kept = [f for f in files if f in tree]
        deleted_hints.extend(f for f in files if f not in tree)
        if kept:
            assignments[bname] = list(kept)  # manifest order preserved

    stale_exclusions = [f for f in ge if f not in tree]

    # --- new files: sorted path, least-load by file count -------------------
    owned = set(f for files in assignments.values() for f in files)
    new_files = sorted(tree - owned - set(ge))
    counts = {b: len(assignments.get(b, [])) for b in buckets}
    order = sorted(buckets, key=natural_key)
    for f in new_files:
        target = min(order, key=lambda b: (counts[b],))  # ties -> natural order
        assignments.setdefault(target, []).append(f)
        counts[target] += 1

    # --- coverage proof ------------------------------------------------------
    # Stale exclusions (file gone from the tree) are diagnostics: excluding a
    # non-existent file is harmless, so only exclusions still present in the
    # tree participate in the coverage proof.
    active_ge = set(ge) - set(stale_exclusions)
    covered = set(f for files in assignments.values() for f in files) | active_ge
    missing_owner = sorted(tree - covered)
    extra_path = sorted(covered - tree)
    if missing_owner:
        raise ValueError(
            "missing owner after planning: %s" % ", ".join(missing_owner)
        )
    if extra_path:
        raise ValueError(
            "extra path not in tree: %s" % ", ".join(extra_path)
        )

    return {
        "assignments": assignments,
        "global_exclude": ge,
        "new_files": new_files,
        "deleted_hints": deleted_hints,
        "stale_exclusions": stale_exclusions,
    }


def check(manifest, tree_files, strict=False, expect_buckets=None):
    """Validate an existing manifest against the tree without reassigning.

    Hard errors: duplicate ownership, overlap, missing owner, bucket names
    outside the expected fixed range (--expect-buckets N: names must be
    exactly service-1..N, mirroring the workflow's fixed-index matrix),
    (strict:) deleted hints / stale exclusions. Returns (ok, report_lines).
    """
    buckets = manifest["buckets"]
    err = validate_bucket_names(manifest, expect_buckets)
    if err:
        return False, ["ERROR: " + err]
    try:
        buckets = manifest["buckets"]
        ge = list(manifest["global_exclude"])
        seen = {}
        for bname, files in buckets.items():
            for f in files:
                if f in seen:
                    raise ValueError(
                        "duplicate ownership: %r owned by %r and %r"
                        % (f, seen[f], bname)
                    )
                seen[f] = bname
        overlap = sorted(set(seen) & set(ge))
        if overlap:
            raise ValueError(
                "bucket/global_exclude overlap: %s" % ", ".join(overlap)
            )
    except ValueError as exc:
        return False, [str(exc)]

    tree = set(tree_files)
    report = []
    deleted = sorted(f for f in seen if f not in tree)
    stale_ge = sorted(f for f in ge if f not in tree)
    missing = sorted(tree - set(seen) - set(ge))
    for f in deleted:
        report.append("DIAG: deleted hint: %s" % f)
    for f in stale_ge:
        report.append("DIAG: stale exclusion: %s" % f)
    if missing:
        report.insert(
            0, "ERROR: missing owner: %s" % ", ".join(missing)
        )
        return False, report
    if strict and (deleted or stale_ge):
        report.insert(0, "ERROR: strict mode: stale entries present")
        return False, report
    report.insert(0, "OK: %d owned + %d excluded = %d tree files"
                  % (len(seen) - len(deleted), len(ge) - len(stale_ge),
                     len(tree)))
    return True, report


def build_exclude_regex(assignments, ge, tree_files, bucket):
    """Anchored -E regex for the bucket, mirroring the fork's
    mutation_buckets.py exclude command: everything NOT owned by the bucket
    is excluded — other buckets' files AND the global exclusions (gremlins
    has no include flag). New files assigned by the planner are owned by
    exactly one bucket, so they are excluded everywhere else. re.escape()
    per path, joined with |, anchored ^( ... )$.

    An unknown (or plan-empty) bucket name raises ValueError instead of
    silently returning a regex that excludes EVERY tree file (review of
    PR #7551, finding 3): with -E excluding everything, gremlins would run
    an empty scope and the job would be green while testing nothing.
    """
    if bucket not in assignments:
        raise ValueError(
            "unknown or empty bucket %r; planned buckets: %s"
            % (bucket, ", ".join(sorted(assignments, key=natural_key))))
    owned = set(assignments[bucket])
    excl = sorted(set(tree_files) - owned)
    if not excl:
        raise ValueError("empty exclude regex for %s" % bucket)
    body = "|".join(re.escape(p) for p in excl)
    return "^(%s)$" % body


def manifest_exclude_regex(manifest, bucket):
    """Anchored -E regex built straight from the manifest (old scheme,
    identical to the fork's `exclude` command): a file unknown to the
    manifest is excluded from nothing and is therefore mutated by every
    bucket — the drift mechanism demonstrated by the D1 experiment.

    A known-but-empty bucket (present in the manifest, zero files) raises
    ValueError instead of returning a regex that excludes only the OTHER
    buckets' files: with an empty scope the bucket would mutate every
    unowned tree file while the job stays green (Task 1.3).
    """
    if bucket not in manifest["buckets"]:
        raise ValueError("unknown bucket %s" % bucket)
    if not manifest["buckets"][bucket]:
        raise ValueError(
            "known-but-empty bucket %r owns no files; the raw regex would "
            "leave every unowned file in scope" % bucket)
    mine = set(manifest["buckets"][bucket])
    others = set(manifest["global_exclude"])
    for name, files in manifest["buckets"].items():
        if name != bucket:
            others.update(files)
    others -= mine
    body = "|".join(re.escape(f) for f in sorted(others))
    return "^(%s)$" % body


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = ap.add_subparsers(dest="cmd", required=True)

    def add_common(p):
        p.add_argument("manifest")
        p.add_argument("tree", help="tree dir or path-list txt file")

    add_common(sub.add_parser("plan"))
    pplan = sub.choices["plan"]
    pplan.add_argument("--expect-buckets", type=int, default=None,
                       metavar="N",
                       help="require bucket names to be exactly "
                       "service-1..N (fixed-index matrix safety)")
    pchk = sub.add_parser("check")
    add_common(pchk)
    pchk.add_argument("--strict", action="store_true")
    pchk.add_argument("--expect-buckets", type=int, default=None,
                      metavar="N",
                      help="require bucket names to be exactly "
                      "service-1..N (fixed-index matrix safety)")
    pexc = sub.add_parser("exclude")
    pexc.add_argument("manifest")
    pexc.add_argument("tree")
    pexc.add_argument("bucket")
    pexc.add_argument("--planned", action="store_true",
                      help="build the regex from the PLANNER output "
                      "(plan-then-exclude) instead of the raw manifest")

    args = ap.parse_args(argv)
    with open(args.manifest, encoding="utf-8") as fh:
        manifest = json.load(fh)
    tree = load_tree(args.tree)

    if args.cmd == "plan":
        try:
            res = plan(manifest, tree, expect_buckets=args.expect_buckets)
        except ValueError as exc:
            print("FATAL: %s" % exc, file=sys.stderr)
            return 1
        res["deterministic"] = True
        res["tree_files"] = len(tree)
        print(json.dumps(res, indent=1, sort_keys=False))
        # Print the plan to the job log (maintainer review item 8): full
        # membership, exclusions, and drift diagnostics.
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
        n_new = len(res["new_files"])
        print(
            "plan: %d buckets, %d assigned, %d new, %d deleted hints, "
            "%d stale exclusions"
            % (
                len(res["assignments"]),
                sum(len(v) for v in res["assignments"].values()),
                n_new,
                len(res["deleted_hints"]),
                len(res["stale_exclusions"]),
            ),
            file=sys.stderr,
        )
        return 0

    if args.cmd == "check":
        ok, report = check(manifest, tree, strict=args.strict,
                           expect_buckets=args.expect_buckets)
        for line in report:
            print(line)
        return 0 if ok else 1

    if args.cmd == "exclude":
        try:
            # Validate the bucket name against the manifest FIRST, for both
            # modes: an unknown name must fail loudly here (exit 1, FATAL on
            # stderr), so the workflow's EXCLUDE="$(...)" command
            # substitution fails the step instead of returning a misleading
            # regex that excludes every file (review of PR #7551, finding 3).
            if args.bucket not in manifest["buckets"]:
                raise ValueError(
                    "unknown bucket %r; manifest buckets: %s"
                    % (args.bucket,
                       ", ".join(sorted(manifest["buckets"],
                                        key=natural_key))))
            if args.planned:
                res = plan(manifest, tree)
                print(build_exclude_regex(res["assignments"],
                                          res["global_exclude"],
                                          tree, args.bucket))
            else:
                print(manifest_exclude_regex(manifest, args.bucket))
        except ValueError as exc:
            print("FATAL: %s" % exc, file=sys.stderr)
            return 1
        return 0
    return 2


if __name__ == "__main__":
    sys.exit(main())

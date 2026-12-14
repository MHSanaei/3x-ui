#!/usr/bin/env python3
"""Service-package buckets for the nightly mutation-testing workflow.

The service package is too big for one job, so .github/mutation/service-buckets.json
assigns every production .go file under internal/web/service/ to exactly one bucket
(or to `global_exclude`). gremlins has no include flag, so a bucket runs with
`-E '^(<every file that is NOT in the bucket>)$'`.

  exclude <bucket>   print that -E regex (used by the workflow)
  check              fail if the tree and the manifest disagree (an unassigned new file
                     would otherwise be silently skipped by every bucket), or if the
                     buckets in the manifest differ from the `bucket:` jobs of mutation.yml
  generate           (re)build the manifest from a gremlins report, keeping the per-file
                     speeds of files it already knows; new files get the median speed

Refresh after an upstream sync:
  gremlins unleash --dry-run -o dryrun.json ./internal/web/service/    (from the repo root)
  scripts/mutation_buckets.py generate --weights dryrun.json [--speeds speeds.json]
`--weights` is the gremlins `-o` report ({"files": [{"file_name": "<path relative to the
service dir>", "mutations": [{"status": "RUNNABLE"}, ...]}, ...]}). `--speeds` is optional:
{"<file>": <minutes per executed mutant>} measured from a real run; it overrides the speeds
stored in the manifest. The bucket count defaults to the current manifest's; the
`bucket:` jobs in mutation.yml must be changed to match (`check` enforces it).
"""
import argparse, json, os, re, statistics, sys

ROOT = os.path.normpath(os.path.join(os.path.dirname(__file__), ".."))
SERVICE = os.path.join(ROOT, "internal", "web", "service")
MANIFEST = os.path.join(ROOT, ".github", "mutation", "service-buckets.json")
SKIP_DIRS = {"testdata", "vendor"}


def tree_files():
    out = set()
    for d, dirs, files in os.walk(SERVICE):
        dirs[:] = [x for x in dirs if x not in SKIP_DIRS]
        for f in files:
            if f.endswith(".go") and not f.endswith("_test.go"):
                out.add(os.path.relpath(os.path.join(d, f), SERVICE).replace(os.sep, "/"))
    return out


def load():
    with open(MANIFEST) as fh:
        return json.load(fh)


WORKFLOW = os.path.join(ROOT, ".github", "workflows", "mutation.yml")


def _buckets_from_yaml(text):
    import yaml

    doc = yaml.safe_load(text)
    include = doc["jobs"]["gremlins"]["strategy"]["matrix"]["include"]
    return {j["bucket"] for j in include if isinstance(j, dict) and "bucket" in j}


_YAML_COMMENT = re.compile(r"(^|\s)#.*$")
# The whole scalar: matching quotes (or none) and then a delimiter or the end of the line,
# so `service-1-disabled` is not read as `service-1`, and `service-10` is not `service-1`.
_BUCKET_VALUE = re.compile(r"\bbucket:\s*(['\"]?)(service-\d+)\1(?=\s*(?:[,}\]]|$))")


def _buckets_from_scan(text):
    """PyYAML-free fallback. Comments are dropped first, so a disabled (commented-out) job
    does not count, then every `bucket: service-N` is taken wherever it sits on the line:
    the matrix jobs are flow mappings (`- { name: ..., bucket: service-1, ... }`), not one
    key per line, and the value may be quoted."""
    out = set()
    for line in text.splitlines():
        line = _YAML_COMMENT.sub("", line)
        out.update(m[1] for m in _BUCKET_VALUE.findall(line))
    return out


def workflow_buckets(text=None, use_yaml=None):
    """Buckets that have an active job in mutation.yml (PyYAML when installed, else a scan)."""
    if text is None:
        with open(WORKFLOW) as fh:
            text = fh.read()
    if use_yaml is None:
        try:
            import yaml  # noqa: F401
            use_yaml = True
        except ImportError:
            use_yaml = False
    return _buckets_from_yaml(text) if use_yaml else _buckets_from_scan(text)


def check(m):
    tree = tree_files()
    seen, errs = {}, []
    for name, files in m["buckets"].items():
        for f in files:
            if f in seen:
                errs.append(f"{f}: in both {seen[f]} and {name}")
            seen[f] = name
    for f in m["global_exclude"]:
        if f in seen:
            errs.append(f"{f}: is global_exclude and in {seen[f]}")
        seen[f] = "global_exclude"
    for f in sorted(tree - set(seen)):
        errs.append(f"{f}: not assigned to any bucket (add it, e.g. via `generate`)")
    for f in sorted(set(seen) - tree):
        errs.append(f"{f}: listed in the manifest ({seen[f]}) but missing in the tree")
    wf = workflow_buckets()
    for b in sorted(wf - set(m["buckets"])):
        errs.append(f"{b}: has a job in mutation.yml but no bucket in the manifest")
    for b in sorted(set(m["buckets"]) - wf):
        errs.append(f"{b}: is in the manifest but has no job in mutation.yml (its files would never be mutated)")
    return errs


def exclude_regex(m, bucket):
    if bucket not in m["buckets"]:
        sys.exit(f"unknown bucket {bucket}")
    mine = set(m["buckets"][bucket])
    others = set(m["global_exclude"])
    for name, files in m["buckets"].items():
        if name != bucket:
            others.update(files)
    others -= mine
    return "^(" + "|".join(re.escape(f) for f in sorted(others)) + ")$"


def runnable_counts(report):
    """{file: RUNNABLE mutants} from a gremlins `-o` report (a dict keyed by path is accepted too)."""
    files = report["files"]
    if isinstance(files, dict):
        return {f: c.get("RUNNABLE", 0) for f, c in files.items()}
    return {
        fe["file_name"]: sum(1 for mu in fe.get("mutations", []) if mu.get("status") == "RUNNABLE")
        for fe in files
    }


def generate(args):
    old, prev = {}, {}
    try:
        prev = load()
        old = prev.get("speed", {})
    except OSError:
        pass
    if args.speeds:
        old = {**old, **json.load(open(args.speeds))}
    nbuckets = args.buckets or len(prev.get("buckets", {}))
    if not nbuckets:
        sys.exit("no existing manifest: pass --buckets N")
    counts = runnable_counts(json.load(open(args.weights)))
    glob = sorted(json.load(open(MANIFEST))["global_exclude"]) if os.path.exists(MANIFEST) else args.global_exclude
    tree = tree_files()
    med = statistics.median(old.values()) if old else 1.0
    speed, items = {}, []
    for f in sorted(tree - set(glob)):
        n = counts.get(f, 0)
        speed[f] = old.get(f, med)
        items.append((n * speed[f], n, f))
    buckets = [[0.0, 0, []] for _ in range(nbuckets)]
    for cost, n, f in sorted(items, key=lambda x: (-x[0], x[2])):
        b = min(buckets, key=lambda b: (b[0], len(b[2])))
        b[0] += cost; b[1] += n; b[2].append(f)
    out = {
        "_comment": "Generated by scripts/mutation_buckets.py; `check` keeps it in sync with the tree.",
        "global_exclude": sorted(glob),
        "buckets": {f"service-{i + 1}": sorted(b[2]) for i, b in enumerate(buckets)},
        "speed": {k: round(v, 6) for k, v in sorted(speed.items())},
        "stats": {f"service-{i + 1}": {"mutants": b[1], "est_minutes": round(b[0] / 1.0, 1)} for i, b in enumerate(buckets)},
    }
    with open(MANIFEST, "w") as fh:
        json.dump(out, fh, indent=1); fh.write("\n")
    print(json.dumps(out["stats"]))


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="cmd", required=True)
    e = sub.add_parser("exclude"); e.add_argument("bucket")
    sub.add_parser("check")
    g = sub.add_parser("generate")
    g.add_argument("--weights", required=True)
    g.add_argument("--buckets", type=int, default=None, help="default: the number in the current manifest")
    g.add_argument("--speeds", default=None, help="optional JSON {file: minutes per mutant}")
    g.add_argument("--global-exclude", nargs="*", default=[])
    a = p.parse_args()
    if a.cmd == "generate":
        return generate(a)
    m = load()
    if a.cmd == "exclude":
        print(exclude_regex(m, a.bucket))
    else:
        errs = check(m)
        for e_ in errs:
            print("mutation buckets drift:", e_, file=sys.stderr)
        sys.exit(1 if errs else 0)


if __name__ == "__main__":
    main()

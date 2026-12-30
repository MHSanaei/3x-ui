#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

if [[ -n "$(git status --porcelain)" ]]; then
  echo "working tree is not clean; commit the source first" >&2
  exit 1
fi

branch="$(git branch --show-current)"
if [[ -z "$branch" ]]; then
  echo "not on a branch" >&2
  exit 1
fi
if [[ "$branch" != "test" ]]; then
  echo "panel builds may only be published from the test branch (current: $branch)" >&2
  exit 1
fi

include_legacy="${XUI_INCLUDE_LEGACY_BINARY:-0}"
if [[ "$include_legacy" != "0" && "$include_legacy" != "1" ]]; then
  echo "XUI_INCLUDE_LEGACY_BINARY must be 0 or 1" >&2
  exit 1
fi

source_commit="$(git rev-parse HEAD)"
version="$(tr -d '[:space:]' < internal/config/version)"
go_bin="${GO_BIN:-go}"
work="$(mktemp -d)"
tmp="updates/.x-ui-build"
bundle_stage="updates/.x-ui-bundle"
archive="updates/x-ui-linux-amd64.gz"
bundle_archive="updates/x-ui-linux-amd64-bundle.tar.gz"

cleanup() { rm -rf "$work" "$tmp" "$bundle_stage"; }
trap cleanup EXIT

echo "building frontend bundle"
(cd frontend && npm run build)

echo "building $version from $branch@${source_commit:0:7}"
CGO_ENABLED=1 "$go_bin" build -buildvcs=true -trimpath \
  -ldflags "-s -w -X github.com/mhsanaei/3x-ui/v3/internal/config.buildBranch=$branch -X github.com/mhsanaei/3x-ui/v3/internal/config.buildCustomCommit=$source_commit" \
  -o "$tmp" .

bundle_source="${XUI_BUNDLE_SOURCE:-}"
if [[ -z "$bundle_source" ]]; then
  release_base="https://github.com/MHSanaei/3x-ui/releases/download/v${version}"
  echo "downloading upstream v${version} binaries"
  mkdir -p "$work/upstream"
  curl -fsSL --retry 3 -o "$work/release.tar.gz" "$release_base/x-ui-linux-amd64.tar.gz"
  curl -fsSL --retry 3 -o "$work/release.tar.gz.sha256" "$release_base/x-ui-linux-amd64.tar.gz.sha256"
  expected="$(awk '{print $1}' "$work/release.tar.gz.sha256")"
  actual="$(sha256sum "$work/release.tar.gz" | awk '{print $1}')"
  if [[ -z "$expected" || "$expected" != "$actual" ]]; then
    echo "upstream release checksum mismatch (expected $expected, got $actual)" >&2
    exit 1
  fi
  tar -xzf "$work/release.tar.gz" -C "$work/upstream"
  bundle_source="$work/upstream/x-ui"
fi
bundle_bin="$bundle_source/bin"
if [[ ! -d "$bundle_bin" ]]; then
  bundle_bin="$bundle_source"
fi
if [[ ! -f "$bundle_bin/xray-linux-amd64" ]]; then
  echo "upstream binaries not found in $bundle_bin (set XUI_BUNDLE_SOURCE to an extracted x-ui directory)" >&2
  exit 1
fi

rm -rf "$bundle_stage"
mkdir -p "$bundle_stage/bin"
install -m 0755 "$tmp" "$bundle_stage/x-ui"
install -m 0755 x-ui.sh "$bundle_stage/x-ui.sh"
install -m 0755 "$bundle_bin/xray-linux-amd64" "$bundle_stage/bin/xray-linux-amd64"
if [[ -f "$bundle_bin/mtg-linux-amd64" ]]; then
  install -m 0755 "$bundle_bin/mtg-linux-amd64" "$bundle_stage/bin/mtg-linux-amd64"
fi
shopt -s nullglob
for file in "$bundle_bin"/geoip*.dat "$bundle_bin"/geosite*.dat; do
  install -m 0644 "$file" "$bundle_stage/bin/$(basename "$file")"
done
shopt -u nullglob
for dir in scripts deploy; do
  if [[ -d "$bundle_source/$dir" ]]; then
    mkdir -p "$bundle_stage/$dir"
    cp -a "$bundle_source/$dir/." "$bundle_stage/$dir/"
  fi
done

bundle_members=(x-ui x-ui.sh)
for file in "$bundle_stage"/bin/*; do
  bundle_members+=("bin/$(basename "$file")")
done
for dir in scripts deploy; do
  if [[ -d "$bundle_stage/$dir" ]]; then
    while IFS= read -r -d '' file; do
      bundle_members+=("${file#"$bundle_stage/"}")
    done < <(find "$bundle_stage/$dir" -type f -print0 | sort -z)
  fi
done
rm -f "$bundle_archive"
tar -czf "$bundle_archive" -C "$bundle_stage" "${bundle_members[@]}"
bundle_sha="$(sha256sum "$bundle_archive" | awk '{print $1}')"
bundle_size="$(stat -c%s "$bundle_archive")"

legacy_sha=""
legacy_size=""
if [[ "$include_legacy" == "1" ]]; then
  rm -f "$archive"
  gzip -9 -n -c "$tmp" > "$archive"
  legacy_sha="$(sha256sum "$archive" | awk '{print $1}')"
  legacy_size="$(stat -c%s "$archive")"
fi

if [[ "$include_legacy" == "1" ]]; then
  git add "$bundle_archive" "$archive"
else
  git add "$bundle_archive"
fi
git commit -m "build(panel): $branch @ ${source_commit:0:7}"
build_commit="$(git rev-parse HEAD)"

python3 - "$branch" "$source_commit" "$build_commit" "$version" \
  "$archive" "$legacy_sha" "$legacy_size" \
  "$bundle_archive" "$bundle_sha" "$bundle_size" <<'PY'
import json
import subprocess
import sys
from datetime import datetime, timezone
from pathlib import Path

(
    branch,
    source_commit,
    build_commit,
    version,
    archive,
    legacy_sha,
    legacy_size,
    bundle_archive,
    bundle_sha,
    bundle_size,
) = sys.argv[1:]
path = Path("updates/index.json")
if path.exists():
    data = json.loads(path.read_text())
else:
    data = {"schema": 1, "branch": branch, "builds": []}
if data.get("branch") != branch:
    data = {"schema": 1, "branch": branch, "builds": []}
message = subprocess.check_output(
    ["git", "log", "-1", "--format=%s", source_commit], text=True
).strip()
build = {
    "commit": build_commit,
    "sourceCommit": source_commit,
    "version": version,
    "message": message,
    "builtAt": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
}
if legacy_sha:
    build.update({
        "archive": archive,
        "sha256": legacy_sha,
        "size": int(legacy_size),
    })
build.update({
    "bundle": bundle_archive,
    "bundleSha256": bundle_sha,
    "bundleSize": int(bundle_size),
})
builds = [b for b in data.get("builds", []) if b.get("commit") != build_commit]
data["builds"] = [build, *builds][:20]
path.write_text(json.dumps(data, ensure_ascii=False, indent=2) + "\n")
PY

git add updates/index.json
git commit -m "chore(panel): publish $branch @ ${source_commit:0:7}"
if [[ -n "$legacy_sha" ]]; then
  echo "published $build_commit (bundle $bundle_sha, binary $legacy_sha)"
else
  echo "published $build_commit (bundle $bundle_sha)"
fi

# Panel build channel

This directory is the update source for the custom panel.

- `index.json` — published builds for this branch, newest first.
- `x-ui-linux-amd64-bundle.tar.gz` — the panel binary, `x-ui.sh`, the Xray and
  mtg binaries, geo databases, and release scripts under `scripts/` and
  `deploy/` from the matching upstream release.
- `x-ui-linux-amd64.gz` — the legacy binary-only archive. New builds omit it by
  default; it is only produced by a bridge build.

## Publishing

Run from a clean checkout on the branch that should receive the build:

```bash
scripts/publish-panel-build.sh
```

The script builds the panel and a bundle from the official release tarball for
the same version. Set `XUI_BUNDLE_SOURCE` to an extracted `x-ui` release
directory when the release should not be downloaded from GitHub. It creates a
`build(panel): ...` commit containing the archives, then a
`chore(panel): publish ...` commit that prepends the build to `index.json`.
Push the branch after publishing:

```bash
git push origin test
```

The panel downloads:

```text
https://raw.githubusercontent.com/<owner>/<repo>/<build-commit>/updates/x-ui-linux-amd64-bundle.tar.gz
```

New builds are bundle-only. The older updater understands only the binary
archive, so a bundle-only entry is ignored by it. The first build that carries
the bundle-capable updater must therefore be published as a bridge, with both
artifacts:

```bash
XUI_INCLUDE_LEGACY_BINARY=1 scripts/publish-panel-build.sh
```

After that bridge is installed, later bundle-only builds can be installed from
the panel. A new upstream release is published by merging it into `test` and
rerunning the script; the Go toolchain in the build environment must satisfy
that release's `go.mod`, while the server only receives the already-built
binary. Service-unit files are never replaced by the in-panel updater.

The upload is intentionally manual. GitHub Actions release/docker builds are
disabled so every published binary goes through this script.

Before every install the panel writes a consistent database copy to
`<XUI_DB_FOLDER>/backups` (default `/etc/x-ui/backups`): `panel-*.db` for
SQLite or `panel-*.dump` for PostgreSQL, exactly the format Backup & Restore
accepts. It keeps the newest five and removes legacy tar.gz snapshots. The
previous files are kept under `<XUI_MAIN_FOLDER>/updates/previous-payload` for
the restore button. The updater never restores a database backup automatically.

On Linux the updater snapshots the files it will replace, installs the bundle,
and sends the panel `SIGUSR2`; it then stops its servers and Xray child, closes
the database, and re-execs the new binary with the same PID. That also works
when the panel is PID 1 in a Docker container. If re-exec is unavailable, the
restarter falls back to systemctl, rc-service, or service. A failed restart
restores the complete previous file set.

A branch whose `updates/index.json` is missing or unreachable is rendered as an
empty build list with the fetch warning, not as a dialog error. The panel stays
usable and the current version is unaffected.

## Download budgets

Panel metadata requests use a short timeout so the update dialog opens even when
GitHub is slow. A build archive is tens of megabytes and has its own
30-minute budget; a slow link must not fail with `Client.Timeout` while reading
the body.

## Update status and reload

The updater records `pending` before the download and `failed` if installation
aborts, so the modal can follow a run even when the POST response is lost while
the panel re-execs. The restart script waits briefly before re-exec, and the
modal falls back to polling the run id and reloading on success.

## Publication branch

Only the `test` branch is published. The publish script refuses any other
branch so update-channel builds cannot accidentally land on a feature branch.

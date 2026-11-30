> **Upstream Documentation:** [MHSanaei/3x-ui Original README](https://github.com/MHSanaei/3x-ui/blob/main/README.md) · [Official Documentation](https://docs.sanaei.dev)

> [!WARNING]
> **Disclaimer:** All modifications, scripts, and automation workflows in this fork were written and maintained entirely by AI (GitHub Copilot). Provided **as-is** without warranty of any kind — **use at your own risk**.

# 3X-UI (Ad-Free Fork)

<p align="left">
  <a href="https://github.com/yakural/3x-ui/releases"><img src="https://img.shields.io/github/v/release/yakural/3x-ui" alt="Release"></a>
  <a href="https://github.com/yakural/3x-ui/actions"><img src="https://img.shields.io/github/actions/workflow/status/yakural/3x-ui/release.yml.svg" alt="Build"></a>
  <a href="https://www.gnu.org/licenses/gpl-3.0.en.html"><img src="https://img.shields.io/badge/license-GPL%20V3-blue.svg?longCache=true" alt="License"></a>
</p>

A clean, ad-free downstream build of [MHSanaei/3x-ui](https://github.com/MHSanaei/3x-ui) for managing [Xray-core](https://github.com/XTLS/Xray-core) servers.

## What This Fork Changes

- **No sponsor placements or outbound ad requests** — disables remote sponsor feed and logo fetching in the backend, and removes login/dashboard sponsor banners, the `/sponsors` route and page, command-palette sponsor entries, and sidebar donate links.
- **Self-contained installation & upgrades** — `install.sh`, `update.sh`, `x-ui.sh`, and the in-panel updater all point to `yakural/3x-ui` releases with SHA-256 verification, so updating the panel never overwrites your installation back to an ad-enabled binary.
- **100% upstream compatible** — database schemas (SQLite and PostgreSQL), Xray configurations, subscriptions, API tokens, and multi-node sync remain identical to upstream.

---

## Quick Start

### Install Latest Stable Release

```bash
bash <(curl -Ls https://raw.githubusercontent.com/yakural/3x-ui/main/install.sh)
```

### Install a Specific Version

```bash
bash <(curl -Ls https://raw.githubusercontent.com/yakural/3x-ui/main/install.sh) v3.12.0
```

### Install Rolling Dev Build (`main`)

```bash
bash <(curl -Ls https://raw.githubusercontent.com/yakural/3x-ui/main/install.sh) dev-latest
```

### Unattended / Cloud-Init Install

Pipe with no TTY or set `XUI_NONINTERACTIVE=1` to install without interactive prompts. Generated credentials are written to `/etc/x-ui/install-result.env` (`0600`):

```bash
curl -fsSL https://raw.githubusercontent.com/yakural/3x-ui/main/install.sh | XUI_NONINTERACTIVE=1 bash
```

---

## Switching from Upstream & Updating

### Migrate an Existing Upstream Installation

If you already run upstream `MHSanaei/3x-ui`, switch in place without losing your database (`/etc/x-ui/x-ui.db` or PostgreSQL), SSL certificates, or custom `bin/` geo files:

```bash
bash <(curl -Ls https://raw.githubusercontent.com/yakural/3x-ui/main/update.sh)
# Refresh the local `x-ui` CLI script so future `x-ui update` runs also track this fork:
curl -fsSL https://raw.githubusercontent.com/yakural/3x-ui/main/x-ui.sh -o /usr/bin/x-ui && chmod +x /usr/bin/x-ui
```

### Updating

Once installed from this repository, update normally via either method:

- **Web Panel:** Click the version badge / **Update Panel** on the Overview page.
- **CLI:** Run `x-ui update` (stable channel) or `x-ui update-dev` (rolling dev channel), or open the interactive menu with `x-ui`.

---

## Docker

Run the prebuilt multi-arch image from GitHub Container Registry:

```bash
docker run -d \
  --name 3x-ui \
  --restart unless-stopped \
  --cap-add=NET_ADMIN \
  --cap-add=NET_RAW \
  -p 2053:2053 \
  -v "$PWD/db:/etc/x-ui" \
  -v "$PWD/cert:/root/cert" \
  ghcr.io/yakural/3x-ui:latest
```

Or build and start locally with Docker Compose:

```bash
docker compose up -d
# With bundled PostgreSQL:
docker compose --profile postgres up -d
```

---

## Fork Maintenance & Automated Upstream Sync

This fork includes [`.github/workflows/upstream-sync.yml`](.github/workflows/upstream-sync.yml) and [`.github/workflows/release.yml`](.github/workflows/release.yml) for automated maintenance:

1. **Daily Upstream Sync & AI Review (`upstream-sync.yml`)** — checks `MHSanaei/3x-ui` for new releases, merges into a `sync/upstream-*` branch, verifies ad-free and update-URL invariants, runs **GitHub Copilot CLI** (or an optional OpenAI-compatible API) to review sensitive diffs, and enables GitHub Auto-Merge when approved.
2. **Automated Tagging & Multi-Arch Releases (`release.yml`)** — when a `sync/upstream-vX.Y.Z` PR merges into `main`, it pushes tag `vX.Y.Z`, builds static binaries + SHA-256 checksums for all supported Linux architectures (`amd64`, `arm64`, `armv7`, `armv6`, `armv5`, `386`, `s390x`) and Windows, and promotes the release to `latest`.

### Repository Settings for Maintainers

| Type | Name | Purpose |
| --- | --- | --- |
| Secret | `SYNC_PAT` | Fine-grained PAT with repository (`Contents`, `Pull requests`, `Issues`, `Workflows` read/write) + account (`Copilot Requests`) permissions — powers PR/tag workflow triggers and GitHub Copilot CLI reviews |
| Variable | `COPILOT_MODEL` | Optional model override for GitHub Copilot CLI |
| Secret | `AI_API_KEY` | Optional fallback API key if using an external OpenAI-compatible endpoint instead of GitHub Copilot |

## License

Licensed under the [GNU General Public License v3.0](LICENSE).

# GitHub Copilot Review Instructions (`yakural/3x-ui`)

When reviewing pull requests (especially automated `sync/upstream-*` pull requests from `MHSanaei/3x-ui`), write review summaries in Chinese and enforce these fork invariants:

1. **Zero Ads / Sponsor Placements:** Reject any re-introduction of remote sponsor fetches (`MHSanaei/sponsors`), donate links (`donate.sanaei.dev`), `SponsorSlot` / `SponsorsPage` UI mounts, or orphaned sponsor translation keys (`menu.donate`, `menu.sponsors`, `pages.sponsors.*` across all 14 locale JSON files).
2. **Fork Self-Update Integrity:** Ensure `install.sh`, `update.sh`, `x-ui.sh`, and `internal/web/service/panel/panel.go` continue targeting `yakural/3x-ui` rather than `MHSanaei/3x-ui` for release checks, archive downloads, and updater scripts.
3. **Supply-Chain & Script Safety:** Scrutinize changes in shell scripts (`install.sh`, `update.sh`, `x-ui.sh`), GitHub Actions workflows, `go.mod`, and `frontend/package.json` for unexpected third-party binary downloads, telemetry, or privilege-escalation regressions.

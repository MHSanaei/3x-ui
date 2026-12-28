# Tsubasa inbound

This integration manages an independently installed [Tsubasa](https://github.com/AFK-in-RL/tsubasa) tunnel process alongside, not inside, Xray. It is disabled by default. It does not ship, download, install or update the Tsubasa executable; upstream has its own license and release process. Administrators must review that license and obtain a trusted binary separately. The server runtime is implemented on Linux; client platforms are independent. The adapter accepts 313-series releases from 313.33 onward that report wire protocol 2, subject to config validation and control-socket readiness. New protocol generations require compatibility review. The adapter was tested with v313.33 and v313.43. Later patches are not guaranteed compatible merely because their version is accepted.

## Scope and requirements

- An administrator explicitly configures `XUI_TSUBASA_BINARY` in the panel service environment as an absolute path to a trusted, executable, root- or service-owner-owned file. The file and ancestor directories cannot be writable by other accounts.
- A Linux host with an administrator-provisioned TUN device and the network privileges required by the external executable. Enabling a gateway changes IP forwarding, routes and NAT on that host; assess existing networking and use a disposable host for initial evaluation. No automatic firewall or system setup is provided by the panel.
- One optional local inbound, a UDP listener, and a non-overlapping private IPv4 tunnel prefix (/16 through /30). Each configured client has a unique password, fixed IP address and optional absolute expiry. Saving the inbound with no active clients leaves the core stopped.
- The panel runs a separate managed process and checks its local Unix control socket. Changing the active configuration restarts only that managed core. This may interrupt connected clients. Invalid configuration is not applied, and a failed replacement or expired roster stops the owned core. Review logs if status does not become running.
- `tsubasa://` links are for a compatible client and are not translated into Xray or Clash configurations. Treat these links as credentials. The raw subscription can provide compatible links; the other export formats omit Tsubasa rather than producing an unsupported proxy.
- Traffic quotas, traffic statistics, recurring resets, first-use expiry, IP tracking, multi-node/remote inbounds, Xray routing/fallbacks, and protocol conversion are not supported. The UI and API must reject unsupported settings instead of pretending to enforce them.

## Testing

The standard Go and frontend test suites exercise configuration, client lifecycle, authorization and UI behavior. `TestOfficialBinaryDryRun` can additionally verify configuration and share link generation with a trusted binary supplied through `TSUBASA_TEST_BINARY`. The opt-in Linux tunnel lifecycle test is intended exclusively for a disposable, network-isolated VM fixture, never a production host. It requires the explicitly prepared guest marker and peer namespace, and tests real connectivity plus credential rotation and expiry. It is skipped in ordinary CI.

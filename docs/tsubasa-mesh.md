# Tsubasa isolated mesh service sharing

This is separate from the ordinary [Tsubasa inbound](tsubasa.md). The panel manages an administrator-provisioned Tsubasa anchor for scoped TCP service sharing and relay-only invitations, using the independently installed upstream program. It does not implement arbitrary mesh routes, remote node or gateway administration, exit nodes, LAN-behind routing, automatic peer discovery, or topology deployment. It is off unless the administrator provides a trusted profile. An existing Xray or Tsubasa inbound is not a mesh peer.

The administrator remains responsible for the upstream executable and license, identity provisioning, network namespace, peer transport connectivity, host-side network boundaries, the selected service and upgrades. Do not use this feature to attach untrusted peers to the panel, a management network, or the host network. A namespace alone is not sufficient isolation; provision a private purpose-built link and independent host-side ACLs that prevent access to other host services. Review the topology in a disposable environment first.

## Preparing the dedicated profile

On a supported Linux server, provide the verified Tsubasa core (wire protocol 2; tested versions v313.33 and v313.43) and build the panel's small launcher and read-only guard renderer from the same panel revision:

```sh
go build -o /opt/tsubasa/tsubasa-mesh-launcher ./tools/tsubasa-mesh-launcher
go build -o /opt/tsubasa/tsubasa-mesh-guard ./tools/tsubasa-mesh-guard
```

Keep the executables in a trusted administrator-owned directory; do not put them in a directory writable by other users. The launcher needs the panel service's namespace/network permissions and must not be setuid, setgid or file-capability elevated. It enters only the explicit private network namespace and executes the trusted upstream binary with a fixed configuration. The panel does not install or replace binaries, and the renderer does not apply rules.

Prepare a dedicated named Linux network namespace (not the panel's own namespace), with only `lo` and one private veth interface, an explicitly assigned usable private IPv4 wire address, no default or nonlocal routes, standard kernel policy rules, and IPv4/IPv6 forwarding disabled. The wire interface has no IPv6 address; the separate mesh tunnel is IPv4 only. Provision a separate private, root-owned identity directory (0700) and bootstrap the upstream anchor following the [upstream Mesh documentation](https://github.com/AFK-in-RL/tsubasa). Before starting through the panel, independently confirm the anchor's stable 16-character lowercase hexadecimal ID using its official local control map, stop the provisioning process, and ensure its TUN/listener/control socket are gone. The panel will not adopt an already-running external process or generate an unknown identity. Only stage an anchor with the direct authority to issue scoped invitations; do not reuse ordinary inbound credentials.

Keep the profile outside the database and backups, in a trusted root-controlled location. Example for a private isolated test network; replace **every applicable value** with operator-provisioned values, particularly `ExpectedSelfID` (the example ID is not a real identity):

```json
{
  "ID": "anchor",
  "AdminRoot": "/opt/tsubasa/mesh-state",
  "Binary": "/opt/tsubasa/tsubasa-tun-313.43",
  "Launcher": "/opt/tsubasa/tsubasa-mesh-launcher",
  "NamespacePath": "/run/netns/tsubasa-mesh",
  "GuardBinary": "/usr/sbin/nft",
  "ExpectedSelfID": "1111111111111111",
  "WireInterface": "mesh0",
  "WireAddress": "10.222.10.1/24",
  "ListenPort": 16400,
  "TunnelAddress": "10.253.1.1/24",
  "AllowedPeerEndpoints": ["10.222.10.2:16401", "10.222.10.3:16402"],
  "ShareTCPPorts": [18080]
}
```

The anchor identity state directory is `AdminRoot/ID`. Do not share it with a different process or profile. Set the profile file to root-owned mode 0600 and its path to the trusted absolute `XUI_TSUBASA_MESH_PROFILE` environment value. Only the exact authorized peer UDP endpoint tuples and approved TCP service ports are allowed; service ports must be deliberately provisioned inside the dedicated namespace and not point to panel, host management, or sensitive private services. The tunnel and wire subnets must not overlap.

## Firewall and lifecycle

The administrator installs the exact default-deny nftables policy inside the dedicated namespace. The panel checks that the whole ruleset has the exact allowed structure; it refuses any unexpected extra tables, rules, NAT or forwarding. Render the policy for review with the same profile, then install it **only in the dedicated namespace**, never in the host namespace. Review external boundary ACLs separately. For example (the commands assume the administrator already created the named namespace and trusted profile):

```sh
XUI_TSUBASA_MESH_PROFILE=/opt/tsubasa/mesh-profile.json \
  /opt/tsubasa/tsubasa-mesh-guard > /opt/tsubasa/mesh-guard.nft
# Review the generated file and namespace before applying.
ip netns exec tsubasa-mesh nft -f /opt/tsubasa/mesh-guard.nft
```

Only set the service environment after provisioning is complete. The panel starts the managed mesh process only at explicit administrator-configured panel startup. It checks executable ownership, namespace identity and policy, exact listener and local control socket ownership, and the independently pinned anchor identity. Failure leaves Mesh unavailable, without starting an ordinary gateway or exposing an unmanaged process. Existing Xray and ordinary inbound configuration remain separate. The panel does not reload the profile automatically, install firewall rules, start remote peers or install upstream upgrades. After maintenance/restore, use an explicit operator-controlled panel restart to bring the mesh back if the configuration is still trusted. An uncertain mutation blocks restart until an administrator inspects the actual upstream state; do not remove the marker blindly.

The admin interface supports a single pending 24-hour invitation at a time, relay-only invitations (not an exit-node gateway), scoped sharing of exactly one allowed local TCP service and revocation by stable node ID. A one-time invitation is secret: copy it privately when shown, then the panel does not return it again, log it or include it in normal subscriptions. Do not publish links or tokens. A membership record is not a claim of live connectivity. A revoked membership retains its `out` tombstone; an inactive record is not proof of successful grant. Unsupported or uncertain operations are refused; no arbitrary upstream command proxy is provided.

## Verification and current boundaries

The opt-in `TestIsolatedManagedMeshE2E` is only for an expressly provisioned, disposable no-external-NIC Linux test guest. The actual managed launcher and official v313.33 and v313.43 cores were verified in private shared-L2 namespaces: trusted startup, relay-only and scoped service admission, rejection of invalid/replayed/ordinary credentials, allowed TCP access, denial of adjacent/unauthorized services, revocation and actual post-revoke traffic denial, guard changes causing the owned core to stop, and process/socket/TUN cleanup. Ordinary CI exercises parser, profile and authorization boundaries without starting a privileged tunnel. Do not run the integration test in a production host namespace.

The panel integrates a restricted local administrative use of Mesh, not every upstream mesh or client-only capability. A remote relay or an upstream client can be configured separately with the upstream tools; the panel does not orchestrate arbitrary remote routes or exit nodes. Upstream version or behavior changes require a fresh compatibility review.

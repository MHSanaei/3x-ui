# SMProxy integration

The **Subscription → SMProxy** tab supplies an opt-in native response-header preset
and a separate **Allow encrypted SMProxy import links** switch. Both default off.
Existing shared title, support, announcement, quota/expiry and update interval
remain available without enabling the preset. The existing base64-body option is
encoding, not crypt2 encryption.

## Request identity and metadata

SMProxy uses `SMProxy/<version>/<build>-<platform>`. Detection is an anchored,
case-insensitive `SMProxy/` prefix and covers Android/Android TV, iOS/iPadOS,
macOS, tvOS, Windows/Linux and BrowserChromium/Edge/Firefox identities. It never
impersonates Happ/INCY/Mikan. Existing X-Hwid registration, block/limit enforcement,
rate limits and response-format negotiation are unchanged. Browser HWIDs are
installation IDs, not hardware identifiers.

Enable response headers and add the native headers you need in the editor. Its
choices and the server's validator share `internal/smproxy/headers.json`.
Omitted rows emit nothing; explicit empty/off values remain meaningful. Selected
native fields are applied after common metadata and override the same header.
Other clients never receive the preset. Unicode/multiline text and JSON appearance
values use `base64:`; HTTP header injection, duplicate names, unknown/transport
headers and excessive sizes are rejected. At most64 selected headers,64KiB JSON,
8192 UTF-8 bytes per value.

Examples (JSON stored in `subSMProxyHeaders`):

```json
[
  {"name":"s-providerid","value":"YOUR_ISSUED_PROVIDER_ID"},
  {"name":"profile-description","value":"Your service description"},
  {"name":"s-dns","value":"https://resolver.example/dns-query"},
  {"name":"s-resolve","value":"off"},
  {"name":"s-hide-protocol","value":"0"},
  {"name":"routing-update-url","value":"https://routing.example/profile.json"}
]
```

The editor covers native routing/geo sources, DNS/resolve/fragment/noise/PQ,
provider/contact/banner/renewal, migration/fallback, per-app lists, protocol
visibility, appearance/fonts/layout/actions and typed app preferences via
`s-settings`, plus documented compatible aliases. Field values and platform
limits follow the [SMProxy metadata contract](https://docs.smproxy.io/en/dev-docs/subscription-metadata/).
A provider supplies its own issued ID. The client independently validates active
provider privileges; this integration cannot activate them or bypass that gate.
Unmanaged clients receive no new overrides.

Per-user `Subscription-Userinfo` and X-Hwid response states remain panel-generated
and cannot be forged in this editor. No group quotas, refill timestamp or cache/
branding device counts are fabricated when the panel has no corresponding source.
Server descriptions are retained for SMProxy. No new server protocol implementation
or Clash YAML capability is claimed.

## Ordinary import and crypt2

The public subscription page includes SMProxy on Android and iOS, with a normal
`smproxy://add?url=<percent-encoded exact URL>` action. Existing store/device routes
are not repointed. The panel client's QR dialog has a separate SMProxy tab.

With encrypted links enabled, the user explicitly selects **crypt2**. The private
panel endpoint is `POST /panel/api/clients/smproxyLink/:id` under the existing session/
bearer authorization. It reads the current subscription URL for that client,
checks subscription/generation availability, encrypts locally and rechecks the
source and gate before returning only `{success,msg,obj:{encryptedLink}}` with
`Cache-Control: no-store`. Errors contain no source URL. Close/source/gate changes
retire pending UI results. Encryption errors are visible; no silent plain fallback.

On the public page, choosing crypt2 reloads the same token-authorized page with
`smproxy=crypt2`; only after its existing subscription lookup succeeds does the
server generate a link for that page's own subscription URL. No public client-ID
API is added. Ordinary mode removes the selector. The QR renderer separately
handles capacity limits and retains text Copy when a valid URL is too large.
The ordinary page URL is still visible: encrypted import is not DRM.

Wire format: `smproxy://crypt2/` + unpadded base64url of
`kid8 || wrapped384 || nonce12 || ciphertext || tag16`. The public RSA-3072 SPKI
key's SHA-256 first8bytes are `b9e3c20a4eaedb4d`. A fresh32-byte AES key is wrapped
with OAEP-SHA256/MGF1-SHA256 (empty label); AES-256-GCM uses a fresh12-byte nonce,
AAD `SMProxy crypt2` and16-byte tag. The original URL's UTF-8 query/fragment are
preserved. Sources are absolute HTTP(S), no userinfo, control/whitespace or values
above8192bytes. No external encryption service, private app key or closed client
source is included. This encrypts the import URL, not the subscription response.

[Public format and key](https://docs.smproxy.io/en/dev-docs/deep-links-smproxy/),
[request headers](https://docs.smproxy.io/en/dev-docs/request-headers-client-server/),
[provider restrictions](https://docs.smproxy.io/en/dev-docs/what-needs-an-active-provider-id/).

## Verification

- Actual HTTP subscription/Info routes: SMProxy header isolation, standard quota,
  explicit encrypted import, ordinary default and invalid token rejection.
- Disposable SQLite settings roundtrip; current-source/gate changes and cancellation
  during encryption; private endpoint envelopes/errors/no-store.
- Generated-key crypt2 decryption roundtrip, Unicode/query/fragment, key identity,
  fresh randomness, tamper rejection and input bounds.
- Existing subscription HWID/Happ/INCY tests and new UI plain/encrypted/error/stale
  result cases. Browser tests use isolated synthetic fixtures, no real VPN service.
- `make verify` is the project-wide gate. External PostgreSQL/core/node/scale tests
  retain their existing environment-dependent skip conditions.

import { z } from 'zod';
import {
  NodeFleetCountsSchema,
  NodeMasterViewSchema,
  NodeOnlineObservationSchema,
  NodeTelemetrySchema,
} from '@/generated/zod';

export const NodeRecordSchema = z
  .object({
    id: z.number(),
    name: z.string().optional(),
    remark: z.string().optional(),
    scheme: z.string().optional(),
    address: z.string().optional(),
    port: z.number().optional(),
    basePath: z.string().optional(),
    apiToken: z.string().optional(),
    hasApiToken: z.boolean().optional(),
    enable: z.boolean().optional(),
    status: z.string().optional(),
    configDirty: z.boolean().optional(),
    // Shared routing: the operator's choice, the hash the node confirmed, and its refusal.
    sharedRouting: z.boolean().optional(),
    routingHash: z.string().optional(),
    routingError: z.string().optional(),
    latencyMs: z.number().optional(),
    cpuPct: z.number().optional(),
    memPct: z.number().optional(),
    netDown: z.number().optional(),
    heartbeatAgeMillis: z.number().nonnegative().optional(),
    netUp: z.number().optional(),
    xrayVersion: z.string().optional(),
    panelVersion: z.string().optional(),
    uptimeSecs: z.number().optional(),
    unavailableMetrics: z.array(z.string()).optional(),
    telemetry: NodeTelemetrySchema.optional(),
    inboundCount: z.number().optional(),
    clientCount: z.number().optional(),
    onlineCount: z.number().optional(),
    // Clients online on the node itself, including inbounds this panel does not sync.
    onlineTotalCount: z.number().optional(),
    onlineObservation: NodeOnlineObservationSchema.nullish(),
    activeCount: z.number().optional(),
    disabledCount: z.number().optional(),
    depletedCount: z.number().optional(),
    lastHeartbeat: z.number().optional(),
    lastError: z.string().optional(),
    // Xray state captured from the remote node's own /panel/api/server/status.
    // Lets the nodes list show a distinct indicator when the panel API is reachable
    // (status=online) but the Xray core on that node has failed.
    xrayState: z.string().optional(),
    xrayError: z.string().optional(),
    allowPrivateAddress: z.boolean().optional(),
    // '' on a transitive sub-node: a projection of the node below, which has no
    // connection settings on this panel, so Go sends both modes empty.
    tlsVerifyMode: z.enum(['verify', 'skip', 'pin', 'mtls', '']).optional(),
    pinnedCertSha256: z.string().optional(),
    inboundSyncMode: z.enum(['all', 'selected', '']).optional(),
    // Backend serializes a nil []string as null for nodes saved before #5178.
    inboundTags: z.array(z.string()).nullish(),
    // Sent with an edit only: the inboundTags that it started from.
    knownInboundTags: z.array(z.string()).optional(),
    outboundTag: z.string().optional(),
    // Multi-hop node tree (#4983): a node's stable GUID, its parent's GUID, and
    // whether it's a read-only transitive sub-node surfaced from a downstream node.
    guid: z.string().optional(),
    parentGuid: z.string().optional(),
    transitive: z.boolean().optional(),
    // Unique in the tree, where copies of a server share a GUID.
    key: z.string().optional(),
    parentKey: z.string().optional(),
  })
  .loose();

export const NodeListSchema = z.array(NodeRecordSchema);
export const NodeOverviewSchema = z.object({
  nodes: NodeListSchema,
  master: NodeMasterViewSchema,
  fleet: NodeFleetCountsSchema,
});

export const ProbeResultSchema = z
  .object({
    status: z.string(),
    unavailableMetrics: z.array(z.string()).optional(),
    latencyMs: z.number().optional(),
    xrayVersion: z.string().optional(),
    error: z.string().optional(),
    // Present on successful probe; used to surface "connected to panel, but xray failed on node".
    xrayState: z.string().optional(),
    xrayError: z.string().optional(),
  })
  .loose();

export const NodeFormSchema = z
  .object({
    id: z.number().optional(),
    name: z.string().trim().min(1, 'pages.nodes.toasts.fillRequired'),
    remark: z.string().optional(),
    scheme: z.enum(['http', 'https']),
    address: z.string().trim().min(1, 'pages.nodes.toasts.fillRequired'),
    port: z.number().int().min(1).max(65535),
    basePath: z.string(),
    // mTLS nodes authenticate via the client certificate, so the token is optional
    // there; every other verify mode still requires one (matches remote.do()).
    apiToken: z.string().trim(),
    hasStoredToken: z.boolean().optional().default(false),
    enable: z.boolean(),
    allowPrivateAddress: z.boolean(),
    tlsVerifyMode: z.enum(['verify', 'skip', 'pin', 'mtls']),
    pinnedCertSha256: z.string().optional().default(''),
    inboundSyncMode: z.enum(['all', 'selected']).optional().default('all'),
    // Unmounted when sync mode is "all" (absent from antd onFinish values) and
    // serialized as null by the backend for a nil slice — tolerate both.
    inboundTags: z
      .array(z.string())
      .nullish()
      .transform((tags) => tags ?? []),
    outboundTag: z.string().optional(),
  })
  .superRefine((val, ctx) => {
    if (val.tlsVerifyMode !== 'mtls' && val.apiToken.length === 0 && !val.hasStoredToken) {
      ctx.addIssue({
        code: 'custom',
        path: ['apiToken'],
        message: 'pages.nodes.toasts.fillRequired',
      });
    }
  });

export type NodeServer = Pick<
  z.infer<typeof NodeFormSchema>,
  'scheme' | 'address' | 'port' | 'tlsVerifyMode' | 'pinnedCertSha256'
>;

// As DecodeCertPin in internal/web/runtime/tls_client.go: a pin is written as base64, or as hex with or without colons.
function certPinHex(pin: string): string {
  const written = pin.trim();
  const hex = written.replaceAll(':', '').toLowerCase();
  if (/^[0-9a-f]{64}$/.test(hex)) return hex;
  try {
    const bytes = atob(written.replaceAll('-', '+').replaceAll('_', '/'));
    return Array.from(bytes, (b) => b.charCodeAt(0).toString(16).padStart(2, '0')).join('');
  } catch {
    return written;
  }
}

// As provesSameServer in internal/web/service/node.go: the panel sends a stored token to no other server.
export function provesSameServer(stored: NodeServer, next: NodeServer): boolean {
  const isPinned = (n: NodeServer) => n.scheme === 'https' && n.tlsVerifyMode === 'pin';
  if (isPinned(next)) {
    return (
      isPinned(stored) && certPinHex(stored.pinnedCertSha256) === certPinHex(next.pinnedCertSha256)
    );
  }
  const host = (n: NodeServer) => n.address.trim().toLowerCase();
  if (host(stored) !== host(next) || stored.port !== next.port) return false;
  const unchecked = stored.scheme !== 'https' || stored.tlsVerifyMode === 'skip';
  return (
    unchecked ||
    (next.scheme === 'https' && (next.tlsVerifyMode === 'verify' || next.tlsVerifyMode === 'mtls'))
  );
}

export type NodeRecord = z.infer<typeof NodeRecordSchema>;
export type ProbeResult = z.infer<typeof ProbeResultSchema>;
export type NodeFormValues = z.infer<typeof NodeFormSchema>;

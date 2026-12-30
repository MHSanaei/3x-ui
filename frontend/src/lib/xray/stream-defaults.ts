import {
  GrpcStreamSettingsSchema,
  HttpUpgradeStreamSettingsSchema,
  HysteriaStreamSettingsSchema,
  KcpStreamSettingsSchema,
  TcpStreamSettingsSchema,
  WsStreamSettingsSchema,
  XDriveStreamSettingsSchema,
  XHttpStreamSettingsSchema,
  canonicalizeStreamNames,
} from '@/schemas/protocols/stream';
import { RealityStreamSettingsSchema, TlsStreamSettingsSchema } from '@/schemas/protocols/security';

const NETWORK_KEY_MAP = {
  tcp: 'tcpSettings',
  kcp: 'kcpSettings',
  ws: 'wsSettings',
  grpc: 'grpcSettings',
  httpupgrade: 'httpupgradeSettings',
  xhttp: 'xhttpSettings',
  hysteria: 'hysteriaSettings',
  xdrive: 'xdriveSettings',
} as const;

type SchemaWithParse = { safeParse: (v: unknown) => { success: boolean; data?: unknown } };

function parseOrDefault(schema: SchemaWithParse, value: unknown): unknown {
  const parsed = schema.safeParse(value ?? {});
  if (parsed.success) return parsed.data;
  const fallback = schema.safeParse({});
  return fallback.success ? fallback.data : value;
}

function networkSchemaFor(network: string): SchemaWithParse | null {
  switch (network) {
    case 'tcp':
      return TcpStreamSettingsSchema;
    case 'kcp':
      return KcpStreamSettingsSchema;
    case 'ws':
      return WsStreamSettingsSchema;
    case 'grpc':
      return GrpcStreamSettingsSchema;
    case 'httpupgrade':
      return HttpUpgradeStreamSettingsSchema;
    case 'xhttp':
      return XHttpStreamSettingsSchema;
    case 'hysteria':
      return HysteriaStreamSettingsSchema;
    case 'xdrive':
      return XDriveStreamSettingsSchema;
    default:
      return null;
  }
}

function securitySchemaFor(security: string): { key: string; schema: SchemaWithParse } | null {
  switch (security) {
    case 'tls':
      return { key: 'tlsSettings', schema: TlsStreamSettingsSchema };
    case 'reality':
      return { key: 'realitySettings', schema: RealityStreamSettingsSchema };
    default:
      return null;
  }
}

export function fillStreamDefaults(stream: Record<string, unknown>): Record<string, unknown> {
  const out: Record<string, unknown> = { ...stream };
  canonicalizeStreamNames(out);
  const network = (out.network as string | undefined) ?? 'tcp';
  const security = (out.security as string | undefined) ?? 'none';
  out.network = network;
  out.security = security;
  const subKey = NETWORK_KEY_MAP[network as keyof typeof NETWORK_KEY_MAP];
  const netSchema = networkSchemaFor(network);
  if (subKey && netSchema) {
    out[subKey] = parseOrDefault(netSchema, out[subKey]);
  }
  const sec = securitySchemaFor(security);
  if (sec) {
    out[sec.key] = parseOrDefault(sec.schema, out[sec.key]);
  }
  return out;
}

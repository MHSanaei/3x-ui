import { z } from 'zod';
import { httpRequest } from '@/api/http-init';

const path = '/panel/api/tsubasaMesh';
const id = z.string().regex(/^[a-f0-9]{16}$/);
const port = z.number().int().min(1).max(65535);
const pending = z.object({
  id,
  role: z.enum(['relay', 'guest']),
  expiresAt: z.string().datetime({ offset: true }),
  sharedTcpPort: port.optional(),
});
const node = z.object({
  id,
  name: z.string().max(63),
  role: z.string(),
  active: z.boolean(),
  revoked: z.boolean(),
  local: z.boolean(),
  sharedTcpPort: port.optional(),
});
const map = z.object({
  selfId: id,
  digest: z.string(),
  nodes: z.array(node).max(128),
  // Go may encode empty slices as null.
  pending: z
    .array(pending)
    .max(128)
    .nullable()
    .transform((rows) => rows ?? []),
});
const status = z.discriminatedUnion('available', [
  z.object({ available: z.literal(false) }),
  z.object({ available: z.literal(true), map }),
]);
const invite = pending.extend({
  line: z
    .string()
    .min(32)
    .max(16384)
    .regex(/^tsubasa-(join|share):[a-zA-Z0-9_-]+$/),
});
export type MeshStatus = z.output<typeof status>;
export type MeshInvitation = z.output<typeof invite>;

type Mutation =
  | { kind: 'inviteRelay' }
  | { kind: 'shareTCP'; port: number }
  | { kind: 'revoke'; nodeId: string };

async function request(
  method: 'GET' | 'POST',
  suffix: string,
  body: object | undefined,
  signal: AbortSignal,
) {
  const response = await httpRequest(method, path + suffix, body, {
    signal,
    timeout: 20_000,
    headers: { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' },
    retryCsrf: false,
  });
  const envelope = z
    .object({ success: z.literal(true), obj: z.unknown() })
    .safeParse(response.data);
  if (!envelope.success) throw new Error('Mesh request not confirmed');
  return envelope.data.obj;
}

export async function getMeshStatus(signal: AbortSignal): Promise<MeshStatus> {
  const result = status.safeParse(await request('GET', '/status', undefined, signal));
  if (!result.success) throw new Error('Mesh status not confirmed');
  return result.data;
}

export async function mutateMesh(
  action: Mutation,
  signal: AbortSignal,
): Promise<MeshInvitation | null> {
  if (action.kind === 'revoke') {
    await request('POST', '/revoke', { nodeId: action.nodeId }, signal);
    return null;
  }
  const obj = await request(
    'POST',
    '/' + action.kind,
    action.kind === 'shareTCP' ? { port: action.port } : {},
    signal,
  );
  const result = invite.safeParse(obj);
  if (
    !result.success ||
    (action.kind === 'inviteRelay'
      ? result.data.role !== 'relay' || !result.data.line.startsWith('tsubasa-join:')
      : result.data.role !== 'guest' ||
        result.data.sharedTcpPort !== action.port ||
        !result.data.line.startsWith('tsubasa-share:'))
  ) {
    // Never throw payload, log malformed input, or retry an uncertain mutation.
    throw new Error('Mesh invitation not confirmed');
  }
  return result.data;
}

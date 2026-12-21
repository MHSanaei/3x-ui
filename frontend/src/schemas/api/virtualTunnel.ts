import { z } from 'zod';

export const VirtualTunnelSchema = z.object({
  id: z.number(),
  name: z.string(),
  protocol: z.string(),
  config: z.string(),
  autoStart: z.boolean(),
});

export const VirtualTunnelStatusSchema = z.object({
  id: z.number(),
  running: z.boolean(),
  pid: z.number(),
  startedAt: z.number(),
  exitCode: z.number(),
  error: z.string(),
});

export const VirtualTunnelsResponseSchema = z.object({
  tunnels: z.array(VirtualTunnelSchema),
  statuses: z.array(VirtualTunnelStatusSchema),
});

export const VirtualTunnelLogSchema = z.object({ log: z.string() });

export type VirtualTunnel = z.infer<typeof VirtualTunnelSchema>;
export type VirtualTunnelStatus = z.infer<typeof VirtualTunnelStatusSchema>;

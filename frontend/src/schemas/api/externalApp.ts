import { z } from 'zod';

export const ExternalAppSchema = z.object({
  id: z.number(),
  name: z.string(),
  command: z.string(),
  args: z.string(),
  workDir: z.string(),
  env: z.string(),
  autoStart: z.boolean(),
});

export const ExternalAppStatusSchema = z.object({
  id: z.number(),
  running: z.boolean(),
  pid: z.number(),
  startedAt: z.number(),
  exitCode: z.number(),
  error: z.string(),
});

export const ExternalAppsResponseSchema = z.object({
  apps: z.array(ExternalAppSchema),
  statuses: z.array(ExternalAppStatusSchema),
});

export const ExternalAppLogSchema = z.object({ log: z.string() });

export type ExternalApp = z.infer<typeof ExternalAppSchema>;
export type ExternalAppStatus = z.infer<typeof ExternalAppStatusSchema>;

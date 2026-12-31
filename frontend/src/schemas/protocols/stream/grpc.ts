import { z } from 'zod';

// gRPC stream is the lightest transport — three booleans/strings, no
// header obfuscation. `multiMode` enables multi-stream gRPC (multiple
// concurrent streams over one connection).
export const GrpcStreamSettingsSchema = z.object({
  serviceName: z.string().default(''),
  authority: z.string().default(''),
  multiMode: z.boolean().default(false),
  // Not in the form. The listener reads the first two; JSON subscriptions pass all to clients.
  idle_timeout: z.int32().optional(),
  health_check_timeout: z.int32().optional(),
  permit_without_stream: z.boolean().optional(),
  initial_windows_size: z.int32().optional(),
  user_agent: z.string().optional(),
});
export type GrpcStreamSettings = z.infer<typeof GrpcStreamSettingsSchema>;

import { z } from 'zod';

// The policy level whose timeouts and buffers apply; a cleared field leaves the core's level 0.
export const OptionalUserLevelSchema = z
  .number()
  .int()
  .min(0)
  .nullable()
  .transform((v) => v ?? undefined)
  .optional();

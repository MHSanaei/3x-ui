import { z } from 'zod';

export const AdminViewSchema = z.object({
  id: z.number(),
  username: z.string(),
  role: z.enum(['full_access', 'sudo', 'reseller', 'standard']),
  permissions: z.array(z.string()),
});

export const AdminListSchema = z.array(AdminViewSchema);

export type AdminView = z.infer<typeof AdminViewSchema>;

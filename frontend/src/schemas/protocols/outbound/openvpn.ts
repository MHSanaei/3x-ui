import { z } from 'zod';

export const MAX_OPENVPN_PROFILE_BYTES = 128 * 1024;
export const EXPRESSVPN_MANUAL = 'expressvpn-manual';

export const OpenVPNOutboundSettingsSchema = z.object({
  profile: z.string(),
  username: z.string().default(''),
  password: z.string().default(''),
  disabled: z.boolean().default(false),
  profileMode: z
    .string()
    .refine((value): boolean => value === '' || value === EXPRESSVPN_MANUAL)
    .optional(),
});

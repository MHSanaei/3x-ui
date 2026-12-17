import { z } from 'zod';

export const MAX_OPENVPN_PROFILE_BYTES = 128 * 1024;

export const OpenVPNOutboundSettingsSchema = z.object({
  profile: z.string(),
  username: z.string().default(''),
  password: z.string().default(''),
  disabled: z.boolean().default(false),
  serverName: z.string().optional(),
  // Deprecated: accepted only so previously saved outbounds still parse cleanly.
  profileMode: z.string().optional(),
});

import { z } from 'zod';

export const MAX_OPENVPN_PROFILE_BYTES = 128 * 1024;

export type OpenVPNServerNameResult = { valid: true; value?: string } | { valid: false };

export function normalizeOpenVPNServerName(raw?: string): OpenVPNServerNameResult {
  const value = raw ?? '';
  if (
    new TextEncoder().encode(value).length > 255 ||
    ['\0', '\r', '\n'].some((character) => value.includes(character))
  ) {
    return { valid: false };
  }
  const trimmed = value.trim();
  if (!trimmed) return { valid: true };
  if (/[\s\p{Cc}]/u.test(trimmed)) return { valid: false };
  return { valid: true, value: trimmed };
}

export const OpenVPNOutboundSettingsSchema = z.object({
  profile: z.string(),
  username: z.string().default(''),
  password: z.string().default(''),
  disabled: z.boolean().default(false),
  serverName: z.string().optional(),
  // Deprecated: accepted only so previously saved outbounds still parse cleanly.
  profileMode: z.string().optional(),
});

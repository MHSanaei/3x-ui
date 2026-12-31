import { z } from 'zod';

// The schemes link.ParseLink dispatches on. Only the scheme is checked while typing: the
// server's parser vets the whole link when the client is saved.
export const SHARE_LINK_SCHEMES = [
  'vmess',
  'vless',
  'trojan',
  'ss',
  'hysteria2',
  'hy2',
  'wireguard',
  'wg',
  'masque',
  'vpn',
] as const;

const NATIVE_SHARE_LINK_SCHEMES = new Set<string>(SHARE_LINK_SCHEMES);

export const BLOCKED_CUSTOM_SHARE_LINK_SCHEMES = [
  'http',
  'https',
  'javascript',
  'data',
  'file',
  'mailto',
  'ftp',
  'blob',
  'about',
] as const;

const BLOCKED_CUSTOM_SHARE_LINK_SCHEME_SET = new Set<string>(BLOCKED_CUSTOM_SHARE_LINK_SCHEMES);

const RFC3986_SCHEME = /^[a-zA-Z][a-zA-Z0-9+.-]*$/;

function hasWhitespaceOrControl(value: string): boolean {
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i);
    if (code <= 0x20 || (code >= 0x7f && code <= 0x9f)) return true;
  }
  return /\s/.test(value);
}

export function isNativelyParsedShareLink(value: string): boolean {
  const trimmed = value.trim();
  return SHARE_LINK_SCHEMES.some((scheme) => trimmed.startsWith(`${scheme}://`));
}

export function isValidCustomShareLink(value: string): boolean {
  const trimmed = value.trim();
  if (trimmed === '' || hasWhitespaceOrControl(trimmed)) return false;
  const sep = trimmed.indexOf('://');
  if (sep <= 0 || sep + 3 >= trimmed.length) return false;
  const scheme = trimmed.slice(0, sep);
  if (!RFC3986_SCHEME.test(scheme)) return false;
  const lower = scheme.toLowerCase();
  return !NATIVE_SHARE_LINK_SCHEMES.has(lower) && !BLOCKED_CUSTOM_SHARE_LINK_SCHEME_SET.has(lower);
}

export function isCustomShareLinkScheme(value: string): boolean {
  const trimmed = value.trim();
  if (trimmed === '' || isNativelyParsedShareLink(trimmed)) return false;
  return isValidCustomShareLink(trimmed);
}

export const ExternalShareLinkValueSchema = z
  .string()
  .trim()
  .refine(
    (value) => value === '' || isNativelyParsedShareLink(value) || isValidCustomShareLink(value),
    'pages.clients.externalLinkInvalid',
  );
export const ExternalSubscriptionValueSchema = z
  .string()
  .trim()
  .refine((value) => {
    if (value === '') return true;
    try {
      const url = new URL(value);
      return (url.protocol === 'http:' || url.protocol === 'https:') && url.hostname !== '';
    } catch {
      return false;
    }
  }, 'pages.clients.externalSubscriptionInvalid');

export const ExternalLinkInputSchema = z
  .object({
    kind: z.enum(['link', 'subscription']),
    value: z.string().trim(),
    remark: z.string().trim(),
    enable: z.boolean(),
    expiryTime: z.number().int().min(0),
    namePrefix: z.string(),
  })
  .superRefine((row, ctx) => {
    const schema =
      row.kind === 'subscription' ? ExternalSubscriptionValueSchema : ExternalShareLinkValueSchema;
    const result = schema.safeParse(row.value);
    if (!result.success)
      ctx.addIssue({ code: 'custom', path: ['value'], message: result.error.issues[0].message });
  });

export const ExternalLinkFormSchema = ExternalLinkInputSchema.safeExtend({
  lastFetchAt: z.number(),
  lastFetchError: z.string(),
});
export const ExternalLinksFormSchema = z.object({ externalLinks: z.array(ExternalLinkFormSchema) });
export const ExternalLinksAppendSchema = z.object({
  externalLinks: z
    .array(ExternalLinkInputSchema)
    .refine(
      (rows) => rows.some((row) => row.value !== ''),
      'pages.clients.bulkAppendLinksRequired',
    ),
});

export type ExternalLinkInput = z.infer<typeof ExternalLinkInputSchema>;
export type ExternalLinkRow = z.infer<typeof ExternalLinkFormSchema>;
export type ExternalLinksFormValues = z.infer<typeof ExternalLinksFormSchema>;

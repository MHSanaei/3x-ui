const BLOCKED_SUPPORT_SCHEMES = new Set([
  'javascript:',
  'vbscript:',
  'data:',
  'file:',
  'blob:',
  'filesystem:',
  'about:',
]);

function hasAsciiControl(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) return true;
  }
  return false;
}

export function sanitizeSupportUrl(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed || hasAsciiControl(trimmed)) return '';
  try {
    const parsed = new URL(trimmed);
    const protocol = parsed.protocol.toLowerCase();
    if (BLOCKED_SUPPORT_SCHEMES.has(protocol)) return '';
    if (protocol === 'http:' || protocol === 'https:') {
      return parsed.hostname ? trimmed : '';
    }
    if (protocol === 'mailto:' || protocol === 'tel:') {
      return trimmed.slice(protocol.length).trim() ? trimmed : '';
    }
    return trimmed.toLowerCase().startsWith(`${protocol}//`) &&
      trimmed.slice(protocol.length + 2).trim().length > 0
      ? trimmed
      : '';
  } catch {
    return '';
  }
}

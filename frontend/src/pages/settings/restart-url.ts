import type { PanelRestart } from '@/generated/zod';

function isIp(h: string): boolean {
  if (typeof h !== 'string') return false;
  const v4 = h.split('.');
  if (v4.length === 4 && v4.every((p) => /^\d{1,3}$/.test(p) && Number(p) <= 255)) return true;
  if (!h.includes(':') || !/^[0-9a-fA-F:.]+$/.test(h)) return false;
  try {
    const { hostname } = new URL(`http://[${h}]/`);
    return hostname.startsWith('[') && hostname.endsWith(']');
  } catch {
    return false;
  }
}

interface RestartUrlSettings {
  webBasePath?: string;
  webDomain?: string;
}

// Scheme and port follow the panel only where the browser's own match the listener that
// answered; a proxy or a published port in front of it keeps the address it was reached on.
export function panelUrlAfterRestart(
  current: string,
  restart: PanelRestart | undefined,
  { webBasePath, webDomain }: RestartUrlSettings,
): string {
  const url = new URL(current);
  if (restart) {
    const pageTls = url.protocol === 'https:';
    const pagePort = Number(url.port) || (pageTls ? 443 : 80);
    if (pageTls === restart.tls) url.protocol = restart.nextTls ? 'https:' : 'http:';
    url.port = String(pagePort === restart.port ? restart.nextPort : pagePort);
  }
  if (isIp(url.hostname.replace(/^\[|\]$/g, '')) && webDomain && isIp(webDomain)) {
    url.hostname = webDomain.includes(':') ? `[${webDomain}]` : webDomain;
  }
  let base = webBasePath ? webBasePath.replace(/^\//, '') : '';
  if (base && !base.endsWith('/')) base += '/';
  url.pathname = `/${base}panel/settings`;
  return url.toString();
}

// Validate the local crypt2 envelope before giving it to the OS or QR renderer.
export function validSMProxyLink(link: string): boolean {
  if (!/^smproxy:\/\/crypt2\/[A-Za-z0-9_-]+$/.test(link)) return false;
  try {
    const p = link.slice('smproxy://crypt2/'.length);
    const raw = atob(
      p.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - (p.length % 4)) % 4),
    );
    return (
      raw.length > 420 &&
      raw.length <= 8612 &&
      [185, 227, 194, 10, 78, 174, 219, 77].every((v, i) => raw.charCodeAt(i) === v)
    );
  } catch {
    return false;
  }
}

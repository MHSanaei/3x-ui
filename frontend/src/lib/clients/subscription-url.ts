/** A client's subscription URL, or '' without a base or an ID. Mirrors common.SubscriptionURL in Go. */
export function subscriptionUrl(base: string | undefined, subId: string | undefined): string {
  if (!base || !subId) return '';
  const joinable = base.endsWith('/') || base.includes('?') ? base : `${base}/`;
  return joinable + encodeURIComponent(subId);
}

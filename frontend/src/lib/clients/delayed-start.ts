const DAY_MS = 86_400_000;

// Eight decimals are off by less than half a millisecond, which delayedExpiry rounds away.
export function delayedDaysFromExpiry(expiryTime: number): number {
  return Number((expiryTime / -DAY_MS).toFixed(8));
}

// 0 means never expires, so a period that rounds to nothing becomes one millisecond.
export function delayedExpiry(days: number): number {
  return days > 0 ? Math.min(-1, Math.round(-DAY_MS * days)) : 0;
}

export function delayedDaysLabel(expiryTime: number): string {
  const days = expiryTime / -DAY_MS;
  return days < 0.01 ? '<0.01d' : `${Number(days.toFixed(2))}d`;
}

// The isolate keeps "<0.01d" in order after a Persian or Arabic prefix.
export function delayedStartText(prefix: string, expiryTime: number): string {
  return `${prefix}: \u2066${delayedDaysLabel(expiryTime)}\u2069`;
}

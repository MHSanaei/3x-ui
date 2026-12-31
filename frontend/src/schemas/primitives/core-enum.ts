import { z } from 'zod';

// An enum the core matches in any letter case, where a blank value means its default.
export function coreEnum<const T extends readonly [string, ...string[]]>(
  values: T,
  blank: T[number],
) {
  const canonical = new Map<string, string>(values.map((value) => [value.toLowerCase(), value]));
  canonical.set('', blank);
  return z.preprocess(
    (value) => (typeof value === 'string' ? (canonical.get(value.toLowerCase()) ?? value) : value),
    z.enum(values),
  );
}

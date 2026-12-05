/** Ordinary comma-separated splitting (used for tags and users). */
export function splitCsv(value?: string): string[] {
  if (!value) return [];
  return String(value)
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);
}

/**
 * Matcher-oriented comma splitting that preserves commas inside `{m,n}`
 * quantifiers and `\\` backslash escapes during interactive editing.
 */
export function splitMatcherCsv(value?: string): string[] {
  if (!value) return [];
  const src = String(value);
  const out: string[] = [];
  let depth = 0;
  let start = 0;
  for (let i = 0; i < src.length; i++) {
    const ch = src[i];
    if (ch === '\\') {
      i++;
      continue;
    }
    if (ch === '{') depth++;
    else if (ch === '}' && depth > 0) depth--;
    else if (ch === ',' && depth === 0) {
      const item = src.slice(start, i).trim();
      if (item) out.push(item);
      start = i + 1;
    }
  }
  const tail = src.slice(start).trim();
  if (tail) out.push(tail);
  return out;
}

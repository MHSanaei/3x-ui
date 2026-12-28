/** Ordinary comma-separated splitting (used for tags and users). */
export function splitCsv(value?: string): string[] {
  if (!value) return [];
  return String(value)
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);
}

/**
 * Matcher-oriented comma splitting that preserves nested regexp syntax and
 * backslash escapes during interactive editing.
 */
export function splitMatcherCsv(value?: string): string[] {
  if (!value) return [];
  const src = String(value);
  const out: string[] = [];
  let depth = 0;
  let groupDepth = 0;
  let classStart = -1;
  let quoted = false;
  let start = 0;
  let regexp = /^\s*regexp:/.test(src);
  for (let i = 0; i < src.length; i++) {
    const ch = src[i];
    if (quoted) {
      if (ch === '\\' && src[i + 1] === 'E') {
        quoted = false;
        i++;
      }
      continue;
    }
    if (ch === '\\') {
      if (regexp && classStart === -1 && src[i + 1] === 'Q') quoted = true;
      i++;
      continue;
    }
    if (regexp && classStart !== -1) {
      if (ch === '[' && src[i + 1] === ':') {
        const end = src.indexOf(':]', i + 2);
        if (end !== -1) i = end + 1;
      } else if (
        ch === ']' &&
        i > classStart + 1 &&
        !(i === classStart + 2 && src[classStart + 1] === '^')
      ) {
        classStart = -1;
      }
      continue;
    }
    if (regexp && ch === '[') classStart = i;
    else if (regexp && ch === '(') groupDepth++;
    else if (regexp && ch === ')' && groupDepth > 0) groupDepth--;
    else if (ch === '{') depth++;
    else if (ch === '}' && depth > 0) depth--;
    else if (ch === ',' && depth === 0 && groupDepth === 0) {
      const item = src.slice(start, i).trim();
      if (item) out.push(item);
      start = i + 1;
      regexp = /^\s*regexp:/.test(src.slice(start));
    }
  }
  const tail = src.slice(start).trim();
  if (tail) out.push(tail);
  return out;
}

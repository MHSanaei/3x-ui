/** Ordinary comma-separated splitting (used for tags and users). */
export function splitCsv(value?: string): string[] {
  if (!value) return [];
  return String(value)
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);
}

// xray-core's StringList: an array taken as it is, or one string split on every comma.
export function asStringList(value: unknown): string[] {
  if (typeof value === 'string') return splitCsv(value);
  if (!Array.isArray(value)) return [];
  return value.map((entry) => (typeof entry === 'string' ? entry : ''));
}

/** An input bound to a list. It keeps a comma just typed as an empty last entry, dropped on save. */
export const typedListTransform = {
  input: (value: unknown) => (Array.isArray(value) ? value.join(',') : value),
  output: (raw: unknown) =>
    String(raw ?? '')
      .split(',')
      .map((entry) => entry.trim()),
};

// Splits a matcher list at its commas, except those inside `{m,n}`, a backslash escape
// or, in a `regexp:` entry, a group, a character class or a `\Q...\E` literal.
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
      // Go lets an open \Q quote to the end of the pattern, which here is the next comma.
      if (regexp && classStart === -1 && src[i + 1] === 'Q') quoted = src.includes('\\E', i + 2);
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

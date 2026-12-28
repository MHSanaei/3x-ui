function positionToLineColumn(raw: string, position: number): { line: number; column: number } {
  const clamped = Math.max(0, Math.min(position, raw.length));
  let line = 1;
  let column = 1;
  for (let i = 0; i < clamped; i++) {
    if (raw.charCodeAt(i) === 10) {
      line += 1;
      column = 1;
    } else {
      column += 1;
    }
  }
  return { line, column };
}

function extractLocation(raw: string, message: string): { line: number; column: number } | null {
  const lineCol = /line\s+(\d+)\s+column\s+(\d+)/i.exec(message);
  if (lineCol) {
    return { line: Number(lineCol[1]), column: Number(lineCol[2]) };
  }
  const pos = /position\s+(\d+)/i.exec(message);
  if (pos) {
    return positionToLineColumn(raw, Number(pos[1]));
  }
  return null;
}

// Categorize parser errors from an allow-list so raw input snippets never leak into messages.
function classifyJsonError(message: string): string {
  if (/unterminated string/i.test(message)) return 'Unterminated string';
  if (/end of (?:json )?input|end of data|unexpected eof/i.test(message)) {
    return 'Unexpected end of JSON input';
  }
  if (/expected (?:double-quoted )?property name/i.test(message)) {
    return 'Expected double-quoted property name';
  }
  if (/bad control character|unescaped control character/i.test(message)) {
    return 'Unescaped control character in string';
  }
  if (/bad (?:escaped character|unicode escape)|invalid escape/i.test(message)) {
    return 'Invalid escape sequence in string';
  }
  if (/after property name|expected ':'/i.test(message)) {
    return "Expected ':' after property name";
  }
  if (/after property value|after array element|expected ','|trailing comma/i.test(message)) {
    return 'Invalid separator or trailing comma';
  }
  return 'Invalid JSON syntax';
}

export function formatSafeJsonParseError(prefix: string, raw: string, error: unknown): string {
  const message = error instanceof Error ? error.message : '';
  const category = classifyJsonError(message);
  const location = extractLocation(raw, message);
  if (location) {
    return `${prefix}: ${category} (line ${location.line}, column ${location.column})`;
  }
  return `${prefix}: ${category}`;
}

export function parseJsonObject(
  raw: string,
  prefix: string,
): { ok: true; value: Record<string, unknown> } | { ok: false; error: string } {
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch (error) {
    return { ok: false, error: formatSafeJsonParseError(prefix, raw, error) };
  }
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
    return { ok: false, error: `${prefix}: Expected a JSON object` };
  }
  return { ok: true, value: parsed as Record<string, unknown> };
}

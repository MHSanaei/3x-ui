// Client-side validation for xray-core #6258 sessionIDTable / sessionIDLength.

// Sizes of splithttp.PredefinedTable; any other table is a literal charset.
const PREDEFINED_TABLE_SIZES = new Map<string, number>([
  ['ALPHABET', 26],
  ['Alphabet', 52],
  ['BASE36', 36],
  ['Base62', 62],
  ['HEX', 16],
  ['alphabet', 26],
  ['base36', 36],
  ['hex', 16],
  ['number', 10],
]);
const MIN_SESSION_IDS = 2 ** 31;

// xray-core requires the charset table to be ASCII-only.
export function validateSessionIDTable(_rule: unknown, value: unknown): Promise<void> {
  const str = typeof value === 'string' ? value : '';
  if (str === '') return Promise.resolve();
  // eslint-disable-next-line no-control-regex
  if (/[^\x00-\x7f]/.test(str)) {
    return Promise.reject(new Error('sessionIDTable must contain only ASCII characters'));
  }
  return Promise.resolve();
}

// A dash-range like "8-16" or a single "8". The lower bound must be > 0
// (xray rejects sessionIDLength.from <= 0 when a table is set).
export function validateSessionIDLength(_rule: unknown, value: unknown): Promise<void> {
  const str = typeof value === 'string' ? value.trim() : '';
  if (str === '') return Promise.resolve();
  if (!/^\d+(?:-\d+)?$/.test(str)) {
    return Promise.reject(new Error('Use a length or range, e.g. 8 or 8-16'));
  }
  const parts = str.split('-');
  const from = Number(parts[0]);
  if (!Number.isFinite(from) || from <= 0) {
    return Promise.reject(new Error('sessionIDLength minimum must be greater than 0'));
  }
  if (parts.length === 2 && Number(parts[1]) < from) {
    return Promise.reject(new Error('sessionIDLength range upper bound must be ≥ lower bound'));
  }
  return Promise.resolve();
}

/** Mirrors the core's roomSize: a table needs at least 2^31 IDs over its whole length range. */
export function validateSessionIDRoom(table: unknown, length: unknown): string | undefined {
  if (typeof table !== 'string' || table === '') return undefined;
  const size = PREDEFINED_TABLE_SIZES.get(table) ?? table.length;
  const [from, to = from] = String(length ?? '')
    .trim()
    .split('-')
    .map(Number);
  let ids = size === 1 ? to - from + 1 : 0;
  // Stopping at the minimum keeps the sum exact and a huge range from looping.
  for (let k = from; size > 1 && k <= to && ids < MIN_SESSION_IDS; k++) ids += size ** k;
  return from > 0 && ids >= MIN_SESSION_IDS
    ? undefined
    : 'pages.inbounds.form.sessionIDLengthTooShort';
}

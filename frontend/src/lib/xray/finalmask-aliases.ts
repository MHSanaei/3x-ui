type Raw = Record<string, unknown>;

const SUDOKU_ALIASES = {
  custom_table: 'customTable',
  custom_tables: 'customTables',
  padding_min: 'paddingMin',
  padding_max: 'paddingMax',
};

const isUnset = (value: unknown) => !value || (Array.isArray(value) && value.length === 0);

// The core reads an older name only while the current one is empty.
function sudokuSettings(settings: Raw): Raw {
  const out = { ...settings };
  for (const [alias, key] of Object.entries(SUDOKU_ALIASES)) {
    if (!(alias in out)) continue;
    if (isUnset(out[key])) out[key] = out[alias];
    delete out[alias];
  }
  return out;
}

// A lone size is a range of one, and the editor shows Gecko for a range only.
function salamanderSettings(settings: Raw): Raw {
  const size = String(settings.packetSize ?? '').trim();
  return /^[1-9]\d*$/.test(size) ? { ...settings, packetSize: `${size}-${size}` } : settings;
}

// xray-core #6334 reads the lists first and falls back to the single `length` and `delay`.
function fragmentSettings(settings: Raw): Raw {
  const { length, delay, ...out } = settings;
  const lift = (value: unknown, key: string) => {
    const text = String(value ?? '').trim();
    if (isUnset(out[key]) && text !== '') out[key] = [text];
  };
  lift(length, 'lengths');
  lift(delay, 'delays');
  return out;
}

const SETTINGS_READERS: Readonly<Record<string, (settings: Raw) => Raw>> = {
  sudoku: sudokuSettings,
  salamander: salamanderSettings,
  fragment: fragmentSettings,
};

// The editor drops what it has no field for, so it needs the names and shapes its fields use.
export function canonicalMasks(masks: unknown[]): { next: unknown[]; changed: boolean } {
  const next = masks.map((entry) => {
    const mask = entry as Raw | null;
    if (!mask || typeof mask !== 'object' || typeof mask.type !== 'string') return entry;
    const type = mask.type.toLowerCase();
    const settings = mask.settings as Raw | undefined;
    const read = SETTINGS_READERS[type];
    if (!read || !settings || typeof settings !== 'object') return { ...mask, type };
    return { ...mask, type, settings: read(settings) };
  });
  return { next, changed: JSON.stringify(next) !== JSON.stringify(masks) };
}

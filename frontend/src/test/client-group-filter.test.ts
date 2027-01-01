import { expect, it } from 'vitest';

import { groupFilterCsv } from '@/pages/clients/filters';

// The server splits the filter at its commas: an unquoted "Berlin, Mitte" asked for two other groups.
it('quotes the group names that hold a comma or a quote', () => {
  expect(groupFilterCsv(['Berlin, Mitte', 'vip', 'the "old" ones'])).toBe(
    '"Berlin, Mitte",vip,"the ""old"" ones"',
  );
});

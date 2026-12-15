/// <reference types="vite/client" />
import { describe, expect, it } from 'vitest';

import { formValuesToWirePayload, rawOutboundToFormValues } from '@/lib/xray/outbound-form-adapter';
import { OutboundFormSchema } from '@/schemas/forms/outbound-form';

interface ImportFixture {
  link: string;
  outbound: Record<string, unknown> & { protocol: string; tag: string };
}

// What the server's /panel/api/xray/parseOutboundLink returns for each link, pinned by
// TestParseLinkMatchesImportFixtures in internal/util/link.
const fixtures = import.meta.glob<ImportFixture>(
  '../../../internal/util/link/testdata/import/*.json',
  { eager: true, import: 'default' },
);

describe('outbound form import of server-parsed links', () => {
  it('finds the fixtures', () => {
    expect(Object.keys(fixtures).length).toBeGreaterThan(30);
  });

  it.each(Object.entries(fixtures).map(([path, f]) => [path.split('/').pop(), f] as const))(
    '%s fills a valid form',
    (_name, { outbound }) => {
      const form = rawOutboundToFormValues(structuredClone(outbound));
      const result = OutboundFormSchema.safeParse(form);
      expect(result.error?.issues ?? []).toEqual([]);
      expect(formValuesToWirePayload(form)).toMatchObject({
        protocol: outbound.protocol,
        tag: outbound.tag,
      });
    },
  );

  it('keeps a WireGuard finalmask as the only stream setting', () => {
    const { outbound } = Object.entries(fixtures).find(([path]) =>
      path.endsWith('/wg-fm.json'),
    )![1];
    const saved = formValuesToWirePayload(rawOutboundToFormValues(structuredClone(outbound)));
    expect(saved.streamSettings).toEqual({
      finalmask: (outbound.streamSettings as { finalmask: unknown }).finalmask,
    });
  });
});

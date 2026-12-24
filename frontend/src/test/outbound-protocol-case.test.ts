import { describe, expect, it } from 'vitest';

import { formValuesToWirePayload, rawOutboundToFormValues } from '@/lib/xray/outbound-form-adapter';
import { isOutboundProtocol } from '@/schemas/primitives';

// xray-core lowercases a protocol id in LoadWithID before it resolves the
// handler, so every panel reader has to accept the spellings it accepts.
describe('isOutboundProtocol', () => {
  it.each([
    ['canonical', { protocol: 'freedom' }],
    ['capitalised', { protocol: 'Freedom' }],
    ['upper', { protocol: 'FREEDOM' }],
    ['mixed', { protocol: 'fReEdOm' }],
  ])('matches a %s id', (_name, outbound) => {
    expect(isOutboundProtocol(outbound, 'freedom')).toBe(true);
  });

  it.each([
    ['another protocol', { protocol: 'blackhole' }],
    ['another spelling of another protocol', { protocol: 'Blackhole' }],
    ['missing', {}],
    ['empty', { protocol: '' }],
    ['not a string', { protocol: 42 }],
    ['null', null],
    ['undefined', undefined],
  ])('rejects %s', (_name, outbound) => {
    expect(isOutboundProtocol(outbound, 'freedom')).toBe(false);
  });
});

// The core registers freedom and blackhole under a second name each.
describe('outbound protocol aliases', () => {
  it.each([
    ['direct', 'freedom', { redirect: '127.0.0.1:80' }],
    ['Block', 'blackhole', { response: { type: 'http' } }],
  ])('opens %s as %s instead of an empty VLESS', (alias, protocol, settings) => {
    const saved = formValuesToWirePayload(
      rawOutboundToFormValues({ protocol: alias, tag: 't', settings }),
    );
    expect(saved.protocol).toBe(protocol);
    expect(JSON.parse(JSON.stringify(saved.settings))).toEqual(settings);
  });
});

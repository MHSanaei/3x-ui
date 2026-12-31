import { describe, it, expect } from 'vitest';

import {
  setVlessEncryptionRttMode,
  vlessEncryptionAuthKind,
  vlessEncryptionRttMode,
} from '@/lib/xray/vless-encryption';

const x25519Key = 'kO9pIKKPtoUCzo3ZWfWfp0lQoWCyJC1TqL8oz1hpsFM';
const mlkem768Key = 'A'.repeat(1590);

describe('vlessEncryptionAuthKind', () => {
  const cases: {
    name: string;
    encryption: string;
    want: ReturnType<typeof vlessEncryptionAuthKind>;
  }[] = [
    { name: 'empty string', encryption: '', want: null },
    { name: 'none', encryption: 'none', want: null },
    { name: 'only dots', encryption: '...', want: null },
    {
      name: 'x25519 native',
      encryption: `mlkem768x25519plus.native.600s.${x25519Key}`,
      want: 'x25519',
    },
    {
      name: 'x25519 xorpub',
      encryption: `mlkem768x25519plus.xorpub.600s.${x25519Key}`,
      want: 'x25519_xorpub',
    },
    {
      name: 'x25519 random',
      encryption: `mlkem768x25519plus.random.600s.${x25519Key}`,
      want: 'x25519_random',
    },
    {
      name: 'mlkem768 native',
      encryption: `mlkem768x25519plus.native.600s.${mlkem768Key}`,
      want: 'mlkem768',
    },
    {
      name: 'mlkem768 xorpub',
      encryption: `mlkem768x25519plus.xorpub.600s.${mlkem768Key}`,
      want: 'mlkem768_xorpub',
    },
    {
      name: 'mlkem768 random',
      encryption: `mlkem768x25519plus.random.600s.${mlkem768Key}`,
      want: 'mlkem768_random',
    },
    {
      name: 'two-segment value treated as native',
      encryption: `mlkem768x25519plus.${x25519Key}`,
      want: 'x25519',
    },
  ];

  for (const c of cases) {
    it(c.name, () => {
      expect(vlessEncryptionAuthKind(c.encryption)).toBe(c.want);
    });
  }
});

describe('vlessEncryptionRttMode', () => {
  it('returns null for empty, none, and server lifetime strings', () => {
    expect(vlessEncryptionRttMode('')).toBeNull();
    expect(vlessEncryptionRttMode('none')).toBeNull();
    expect(vlessEncryptionRttMode(`mlkem768x25519plus.native.600s.${x25519Key}`)).toBeNull();
    expect(vlessEncryptionRttMode(`mlkem768x25519plus.${x25519Key}`)).toBeNull();
  });

  it('detects 0rtt and 1rtt in the third dot segment', () => {
    expect(vlessEncryptionRttMode(`mlkem768x25519plus.native.0rtt.${x25519Key}`)).toBe('0rtt');
    expect(vlessEncryptionRttMode(`mlkem768x25519plus.xorpub.1rtt.${mlkem768Key}`)).toBe('1rtt');
    expect(vlessEncryptionRttMode(`mlkem768x25519plus.random.1rtt.100-200-100.${x25519Key}`)).toBe(
      '1rtt',
    );
  });
});

describe('setVlessEncryptionRttMode', () => {
  it('rewrites only the third dot segment between 0rtt and 1rtt', () => {
    const base = `mlkem768x25519plus.xorpub.0rtt.100-200-100.${mlkem768Key}`;
    const oneRtt = setVlessEncryptionRttMode(base, '1rtt');
    expect(oneRtt).toBe(`mlkem768x25519plus.xorpub.1rtt.100-200-100.${mlkem768Key}`);
    expect(setVlessEncryptionRttMode(oneRtt, '0rtt')).toBe(base);
    expect(setVlessEncryptionRttMode(oneRtt, '1rtt')).toBe(oneRtt);
  });

  it('leaves decryption lifetime strings, none, empty, and malformed values unchanged', () => {
    const decryption = `mlkem768x25519plus.native.600s.${x25519Key}`;
    expect(setVlessEncryptionRttMode(decryption, '1rtt')).toBe(decryption);
    expect(setVlessEncryptionRttMode('none', '1rtt')).toBe('none');
    expect(setVlessEncryptionRttMode('', '1rtt')).toBe('');
    expect(setVlessEncryptionRttMode('mlkem768x25519plus.native.0rtt', '1rtt')).toBe(
      'mlkem768x25519plus.native.0rtt',
    );
  });
});

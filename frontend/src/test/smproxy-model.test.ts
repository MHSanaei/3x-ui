import { describe, expect, it } from 'vitest';
import { validSMProxyLink } from '@/lib/smproxy/links';
import { buildSubApps } from '@/pages/sub/subPageModel';

describe('SMProxy import contract', () => {
  it('preserves exact ordinary subscription query and fragment', () => {
    const source = 'https://sub.example/sub/abc?a=b+c&d=%2F#%D0%98%D0%BC%D1%8F';
    for (const apps of Object.values(
      buildSubApps({ subUrl: source, sId: 'abc', subTitle: 'Name' }),
    )) {
      const link = apps.find((a) => a.name === 'SMProxy')?.url;
      expect(link).toBe(`smproxy://add?url=${encodeURIComponent(source)}`);
      expect(new URL(link!).searchParams.get('url')).toBe(source);
    }
  });
  it('never substitutes plaintext for explicit failed crypt2', () => {
    const base = {
      subUrl: 'https://sub.example/sub/abc',
      sId: 'abc',
      subTitle: 'Name',
      smproxyCryptSelected: true,
    };
    expect(buildSubApps(base).android.find((a) => a.name === 'SMProxy')?.url).toBe('');
    expect(
      buildSubApps({ ...base, smproxyEncryptedLink: 'smproxy://crypt2/synthetic' }).android.find(
        (a) => a.name === 'SMProxy',
      )?.url,
    ).toBe('smproxy://crypt2/synthetic');
  });
  it('validates encrypted import envelopes', () => {
    const frame = Buffer.alloc(450);
    Buffer.from('b9e3c20a4eaedb4d', 'hex').copy(frame);
    expect(validSMProxyLink('smproxy://crypt2/' + frame.toString('base64url'))).toBe(true);
    for (const link of [
      'javascript:alert(1)',
      'smproxy://crypt2/abc',
      'happ://crypt5/a',
      'smproxy://add?url=x',
    ])
      expect(validSMProxyLink(link)).toBe(false);
  });
});

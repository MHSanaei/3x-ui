import { describe, expect, it } from 'vitest';

import type { XraySettingsValue } from '@/hooks/useXraySetting';
import { ruleGetter, ruleSetter } from '@/pages/xray/basics/helpers';

function template(rules: unknown[]): XraySettingsValue {
  return { outbounds: [], routing: { rules } } as unknown as XraySettingsValue;
}

const privateDns = {
  type: 'field',
  ruleTag: 'xui-dns-allow',
  ip: ['10.0.0.53'],
  port: '53',
  outboundTag: 'direct',
};
const oneUser = {
  type: 'field',
  user: ['alice@example.com'],
  ip: ['1.1.1.1'],
  outboundTag: 'direct',
};
const commented = {
  type: 'field',
  comment: 'office NAS',
  ip: ['192.168.7.7'],
  outboundTag: 'direct',
};
const switchedOff = { type: 'field', enabled: false, ip: ['9.9.9.9'], outboundTag: 'direct' };
const basic = { type: 'field', enabled: true, ip: ['geoip:ir'], outboundTag: 'direct' };

describe('Basic Routing leaves rules it did not make alone', () => {
  it('shows only the entries that apply to all traffic', () => {
    const t = template([privateDns, oneUser, commented, switchedOff, basic]);
    expect(ruleGetter(t, 'direct', 'ip')).toEqual(['geoip:ir']);
  });

  it('writes its entries into its own rule and keeps every other rule as it was', () => {
    const t = template([privateDns, oneUser, commented, switchedOff, basic]);
    ruleSetter(t, 'direct', 'ip', ['geoip:ir', 'geoip:cn']);
    expect(t.routing?.rules).toEqual([
      privateDns,
      oneUser,
      commented,
      switchedOff,
      { ...basic, ip: ['geoip:ir', 'geoip:cn'] },
    ]);
  });

  it('adds a rule when only rules it does not manage match the outbound', () => {
    const t = template([oneUser]);
    ruleSetter(t, 'direct', 'ip', ['geoip:cn']);
    expect(t.routing?.rules).toEqual([
      oneUser,
      { type: 'field', outboundTag: 'direct', ip: ['geoip:cn'] },
    ]);
  });

  it('removes only its own rule when the list is cleared', () => {
    const t = template([privateDns, oneUser, basic]);
    ruleSetter(t, 'direct', 'ip', []);
    expect(t.routing?.rules).toEqual([privateDns, oneUser]);
  });

  it('reads the comma form the core accepts', () => {
    const t = template([{ outboundTag: 'blocked', protocol: 'bittorrent,tls' }]);
    expect(ruleGetter(t, 'blocked', 'protocol')).toEqual(['bittorrent', 'tls']);
  });
});

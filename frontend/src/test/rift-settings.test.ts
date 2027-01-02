import { describe, expect, it } from 'vitest';
import {
  isValidDnsServer,
  isValidExternalLinkUrl,
  isValidGoRE2Regex,
  isValidGroupId,
  isValidHexColor,
  isValidPublicHttpsUrl,
  isValidRskMirrors,
  isValidRuleMatch,
  isValidUpdateInterval,
  isValidUserAgentRegex,
  nextUniqueId,
  normalizeV1RoutingToStandard,
  parseRiftConfigJson,
  serializeRiftConfig,
  utf8ByteLength,
  validateRiftConfigShape,
} from '@/pages/settings/rift/riftTypes';
import { RIFT_ROUTING_PRESETS, RIFT_THEME_PRESETS } from '@/pages/settings/rift/riftPresets';
import { parseRiftTriggers } from '@/pages/settings/rift/RiftSecuritySubTab';

describe('Rift settings helpers & presets', () => {
  it('validates config JSON shape and rejects malformed types', () => {
    expect(
      validateRiftConfigShape({ version: 1, routing: { standard: { direct: ['geosite:ru'] } } }),
    ).toBeNull();
    expect(validateRiftConfigShape('not-an-object')).toContain('JSON object');
    expect(validateRiftConfigShape({ routing: 'bad' })).toContain('routing must be an object');
    expect(validateRiftConfigShape({ routing: { standard: { direct: [123] } } })).toContain(
      'routing.standard.direct',
    );
    expect(validateRiftConfigShape({ dns: { rules: 'bad' } })).toContain(
      'dns.rules must be an array',
    );
    expect(validateRiftConfigShape({ buttons: ['bad'] })).toContain(
      'buttons must be an array of objects',
    );
  });

  it('parses empty, valid, and invalid config JSON gracefully and localizes errors', () => {
    expect(parseRiftConfigJson('')).toEqual({ config: { version: 1 }, error: null });
    const fakeT = (k: string) => `t:${k}`;
    const bad = parseRiftConfigJson('{invalid', fakeT);
    expect(bad.error).toBe('t:pages.settings.subRiftInvalidJson');
    const ok = parseRiftConfigJson('{"version":1,"hideConfig":true}');
    expect(ok.error).toBeNull();
    expect(ok.config.hideConfig).toBe(true);
  });

  it('preserves proxyGroups, pingConcurrencyScope, version 2, and strips empty theme/buttons in serializeRiftConfig', () => {
    expect(serializeRiftConfig({ version: 1 })).toBe('');
    expect(serializeRiftConfig({ version: 1, theme: {}, buttons: [], emojiTriggers: [] })).toBe('');
    const withProxyGroups = serializeRiftConfig({
      version: 1,
      proxyGroups: [{ name: 'Custom', type: 'select', proxies: ['DIRECT'] }],
    });
    expect(withProxyGroups).toContain('"proxyGroups"');
    const withScope = serializeRiftConfig({
      version: 1,
      pingConcurrencyScope: 'mobile_only',
    });
    expect(withScope).toContain('"pingConcurrencyScope"');
    const withV2 = serializeRiftConfig({ version: 2 });
    expect(withV2).toContain('"version": 2');
  });

  it('normalizes legacy v1 flat routing fields into standard routing', () => {
    const normalized = normalizeV1RoutingToStandard({
      direct_domains: ['geosite:ru'],
      proxy_domains: ['geosite:openai'],
      block_domains: ['geosite:category-ads-all'],
      direct_ips: ['geoip:private'],
    });
    expect(normalized?.standard?.direct).toEqual(['geosite:ru']);
    expect(normalized?.standard?.proxy).toEqual(['geosite:openai']);
    expect(normalized?.standard?.block).toEqual(['geosite:category-ads-all']);
    expect(normalized?.standard?.direct_ips).toEqual(['geoip:private']);
  });

  it('generates collision-free sequential IDs after middle deletions', () => {
    expect(nextUniqueId('btn_', ['btn_2'], 2)).toBe('btn_3');
    expect(nextUniqueId('group_', ['group_1', 'group_3'], 3)).toBe('group_4');
    expect(nextUniqueId('btn_', [], 1)).toBe('btn_1');
  });

  it('validates group IDs against format, reserved names, and duplicates', () => {
    expect(isValidGroupId('ai_group', ['main'])).toBe(true);
    expect(isValidGroupId('', ['main'])).toBe(false);
    expect(isValidGroupId('   ', ['main'])).toBe(false);
    expect(isValidGroupId('PROXY', ['main'])).toBe(false);
    expect(isValidGroupId('direct', ['main'])).toBe(false);
    expect(isValidGroupId('main', ['main'])).toBe(false);
    expect(isValidGroupId('bad space', ['main'])).toBe(false);
  });

  it('counts UTF-8 bytes accurately for multi-byte characters', () => {
    expect(utf8ByteLength('My VPN')).toBe(6);
    expect(utf8ByteLength('Мой VPN')).toBe(10);
    expect(utf8ByteLength('🚀')).toBe(4);
  });

  it('keeps default routing and theme presets valid and free of hardcoded Cyrillic labels', () => {
    const cyrillicRe = /[\u0400-\u04FF]/;
    for (const [id, preset] of Object.entries(RIFT_ROUTING_PRESETS)) {
      const serialized = JSON.stringify(preset);
      expect(cyrillicRe.test(serialized), `preset ${id} contains Cyrillic`).toBe(false);
      expect(
        validateRiftConfigShape({ version: 1, routing: preset.routing, dns: preset.dns }),
      ).toBeNull();
    }
    for (const preset of RIFT_THEME_PRESETS) {
      expect(preset.nameKey).toMatch(/^pages\.settings\.subRiftThemePreset/);
      expect(isValidHexColor(preset.dotColor)).toBe(true);
      expect(validateRiftConfigShape({ version: 1, theme: preset.theme })).toBeNull();
    }
  });

  it('validates Rift User-Agent regex matching Go RE2 rules (named groups, flags, no lookaround/backref)', () => {
    expect(isValidUserAgentRegex('')).toBe(true);
    expect(isValidUserAgentRegex('(?i)^rift(/|\\s|$)')).toBe(true);
    expect(isValidUserAgentRegex('(?i:rift)')).toBe(true);
    expect(isValidUserAgentRegex('a|(?-i)b')).toBe(true);
    expect(isValidUserAgentRegex('(?m-s)foo(?i:bar)')).toBe(true);
    expect(isValidUserAgentRegex('(?P<client>rift)/\\d+')).toBe(true);
    expect(isValidUserAgentRegex('(?=rift)')).toBe(false);
    expect(isValidUserAgentRegex('(?!curl)rift')).toBe(false);
    expect(isValidUserAgentRegex('(?<=a)b')).toBe(false);
    expect(isValidUserAgentRegex('(rift)\\1')).toBe(false);
    expect(isValidUserAgentRegex('(?P<x>a)\\k<x>')).toBe(false);
    expect(isValidUserAgentRegex('(?i:[unclosed)')).toBe(false);
    expect(isValidUserAgentRegex('[unclosed')).toBe(false);
    expect(isValidUserAgentRegex('a'.repeat(2049))).toBe(false);
    expect(isValidGoRE2Regex('US|NL', 128)).toBe(true);
    expect(isValidGoRE2Regex('a'.repeat(129), 128)).toBe(false);
  });

  it('validates client-side field constraints matching server rules', () => {
    expect(isValidPublicHttpsUrl('https://sub.example.invalid/path')).toBe(true);
    expect(isValidPublicHttpsUrl('http://sub.example.invalid/path')).toBe(false);
    expect(isValidPublicHttpsUrl('https://localhost./path')).toBe(false);
    expect(isValidPublicHttpsUrl('https://app.localhost/path')).toBe(false);
    expect(isValidPublicHttpsUrl('https://user:pass@sub.example.invalid/')).toBe(false);
    expect(isValidPublicHttpsUrl('https://127.0.0.1/path')).toBe(false);
    expect(isValidExternalLinkUrl('')).toBe(true);
    expect(isValidExternalLinkUrl('tg://resolve?domain=rift')).toBe(true);
    expect(isValidExternalLinkUrl('mailto:ops@example.invalid')).toBe(true);
    expect(isValidExternalLinkUrl('javascript:alert(1)')).toBe(false);
    expect(isValidUpdateInterval('')).toBe(true);
    expect(isValidUpdateInterval('12')).toBe(true);
    expect(isValidUpdateInterval('0')).toBe(false);
    expect(isValidUpdateInterval('169')).toBe(false);
    expect(isValidUpdateInterval('abc')).toBe(false);
    expect(
      isValidRskMirrors('https://m1.example.invalid/sub/\nhttps://m2.example.invalid/sub/'),
    ).toBe(true);
    expect(
      isValidRskMirrors(
        'https://m1.example.invalid/sub/\nhttps://m2.example.invalid/sub/\nhttps://m3.example.invalid/sub/',
      ),
    ).toBe(false);
    expect(isValidDnsServer('https://1.1.1.1/dns-query')).toBe(true);
    expect(isValidDnsServer('udp://1.1.1.1')).toBe(false);
    expect(isValidDnsServer('8.8.8.8 bad')).toBe(false);
    expect(isValidRuleMatch('geosite:openai')).toBe(true);
    expect(isValidRuleMatch('')).toBe(false);
    expect(isValidRuleMatch('bad\x00rule')).toBe(false);
    expect(isValidHexColor('#38BDF8')).toBe(true);
    expect(isValidHexColor('#38BDF855')).toBe(true);
    expect(isValidHexColor('#12')).toBe(false);
  });

  it('parses JSON array and CSV emoji triggers including single numeric tokens', () => {
    expect(parseRiftTriggers('["🖥","📱"]')).toEqual(['🖥', '📱']);
    expect(parseRiftTriggers('5')).toEqual(['5']);
    expect(parseRiftTriggers('🖥, 📱')).toEqual(['🖥', '📱']);
    expect(parseRiftTriggers('')).toEqual([]);
  });

  it('uses translator callback for config shape errors when provided', () => {
    const fakeT = (key: string, opts?: Record<string, unknown>) =>
      `${key}:${String(opts?.field ?? '')}`;
    expect(validateRiftConfigShape('bad', fakeT)).toBe('pages.settings.subRiftShapeNotObject:');
    expect(validateRiftConfigShape({ routing: 'bad' }, fakeT)).toBe(
      'pages.settings.subRiftShapeFieldObject:routing',
    );
    expect(validateRiftConfigShape({ dns: { rules: 'bad' } }, fakeT)).toBe(
      'pages.settings.subRiftShapeFieldArray:dns.rules',
    );
    expect(validateRiftConfigShape({ emojiTriggers: [1] }, fakeT)).toBe(
      'pages.settings.subRiftShapeFieldStringArray:emojiTriggers',
    );
    expect(validateRiftConfigShape({ buttons: ['x'] }, fakeT)).toBe(
      'pages.settings.subRiftShapeFieldObjectArray:buttons',
    );
  });
});

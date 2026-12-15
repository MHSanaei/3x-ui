import { describe, expect, it } from 'vitest';

import { formatSafeJsonParseError, parseJsonObject } from '@/lib/xray/json-error';

describe('formatSafeJsonParseError and parseJsonObject', () => {
  it('reports actionable category and location for syntax errors', () => {
    const trailingComma = '{\n  "tag": "vless",\n  "protocol": "vless",\n}';
    const res = parseJsonObject(trailingComma, 'JSON');
    expect(res.ok).toBe(false);
    if (!res.ok) {
      expect(res.error).toContain('JSON: Expected double-quoted property name');
      expect(res.error).toContain('line 4');
    }

    const missingComma = '{\n  "tag": "vless"\n  "protocol": "vless"\n}';
    const res2 = parseJsonObject(missingComma, 'Advanced JSON');
    expect(res2.ok).toBe(false);
    if (!res2.ok) {
      expect(res2.error).toContain('Advanced JSON: Invalid separator or trailing comma');
      expect(res2.error).toContain('line 3');
    }

    const unclosed = '{"tag": "vless"';
    const res3 = parseJsonObject(unclosed, 'JSON');
    expect(res3.ok).toBe(false);
    if (!res3.ok) {
      expect(res3.error).toContain('JSON:');
      expect(res3.error).toContain('line 1');
    }

    const eof = '{"tag":';
    const res4 = parseJsonObject(eof, 'JSON');
    expect(res4.ok).toBe(false);
    if (!res4.ok) {
      expect(res4.error).toBe('JSON: Unexpected end of JSON input');
    }
  });

  it('never echoes secret text from malformed JSON or browser parser snippets', () => {
    const secret = 'TOP_SECRET_OPENVPN_PASSWORD_98765';
    const malformed = `{\n  "protocol": "openvpn",\n  "settings": {\n    "password": ${secret}\n  }\n}`;
    const res = parseJsonObject(malformed, 'JSON');
    expect(res.ok).toBe(false);
    if (!res.ok) {
      expect(res.error).not.toContain(secret);
      expect(res.error).not.toContain('TOP_SECRET');
      expect(res.error).toMatch(/^JSON: /);
    }

    // Also guard simulated older V8, Firefox, and Safari error messages that embed raw tokens.
    const safariMsg = formatSafeJsonParseError(
      'JSON',
      malformed,
      new SyntaxError(`JSON Parse error: Unexpected identifier "${secret}"`),
    );
    expect(safariMsg).toBe('JSON: Invalid JSON syntax');
    expect(safariMsg).not.toContain(secret);

    const legacyV8 = formatSafeJsonParseError(
      'Advanced JSON',
      '{\n  "a": 1\n  "b": 2\n}',
      new SyntaxError(`Unexpected token "${secret}" in JSON at position 13`),
    );
    expect(legacyV8).toBe('Advanced JSON: Invalid JSON syntax (line 3, column 3)');
    expect(legacyV8).not.toContain(secret);

    const firefoxMsg = formatSafeJsonParseError(
      'JSON',
      malformed,
      new SyntaxError(
        'JSON.parse: unterminated string literal at line 4 column 18 of the JSON data',
      ),
    );
    expect(firefoxMsg).toBe('JSON: Unterminated string (line 4, column 18)');
  });

  it('rejects valid JSON values that are not plain objects', () => {
    for (const raw of ['[]', '"hello"', '42', 'null', 'true']) {
      const res = parseJsonObject(raw, 'JSON');
      expect(res).toEqual({ ok: false, error: 'JSON: Expected a JSON object' });
    }
  });
});

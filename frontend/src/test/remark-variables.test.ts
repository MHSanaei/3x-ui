import { describe, it, expect } from 'vitest';

import {
  REMARK_VARIABLES,
  expandHostRemarkDisplay,
  hasRemarkTokens,
  previewRemark,
  wrapToken,
  type HostRemarkDisplayContext,
} from '@/lib/remark/remarkVariables';

describe('remark variables', () => {
  it('wrapToken / hasRemarkTokens', () => {
    expect(wrapToken('EMAIL')).toBe('{{EMAIL}}');
    expect(hasRemarkTokens('hi {{EMAIL}}')).toBe(true);
    expect(hasRemarkTokens('plain')).toBe(false);
  });

  it('previewRemark substitutes known tokens and drops unknown', () => {
    expect(previewRemark('plain text')).toBe('plain text');
    expect(previewRemark('{{EMAIL}}')).toBe('john');
    expect(previewRemark('{{EMAIL}} · {{TRAFFIC_LEFT}} · {{DAYS_LEFT}}d')).toBe(
      'john · 41.60GB · 12d',
    );
    expect(previewRemark('{{NOT_A_TOKEN}}')).toBe('');
  });

  it('every catalog token previews to its own sample', () => {
    for (const v of REMARK_VARIABLES) {
      expect(v.sample.length).toBeGreaterThan(0);
      expect(previewRemark(wrapToken(v.token))).toBe(v.sample);
    }
  });

  it('previews single-brace aliases only when opted in', () => {
    const hostVars = REMARK_VARIABLES.filter((v) => v.token !== 'HOST');
    expect(hasRemarkTokens('{EMAIL}')).toBe(false);
    expect(hasRemarkTokens('{EMAIL}', true)).toBe(true);
    expect(hasRemarkTokens('plain', true)).toBe(false);
    expect(previewRemark('{EMAIL}')).toBe('{EMAIL}');
    expect(previewRemark('{EMAIL}', hostVars, false, true)).toBe('john');
    expect(previewRemark('{EMAIL}-{{DAYS_LEFT}}d', hostVars, false, true)).toBe('john-12d');
    // {HOST} is not an alias in either implementation — it stays literal;
    // the self-reference case is the double-brace {{HOST}}, excluded here.
    expect(previewRemark('A{HOST}B', hostVars, false, true)).toBe('A{HOST}B');
    expect(previewRemark('{{HOST}}', hostVars, false, true)).toBe('');
    // Unknown single-brace text stays literal, like the backend leaves it.
    expect(previewRemark('{EMAIL} {NOPE}', hostVars, false, true)).toBe('john {NOPE}');
    // Prototype-chain keys must not resolve through Object.prototype.
    expect(previewRemark('{constructor} {EMAIL}', hostVars, false, true)).toBe(
      '{constructor} john',
    );
    expect(previewRemark('{__proto__}|{{EMAIL}}', hostVars, false, true)).toBe('{__proto__}|john');
    expect(previewRemark('{NOPE} {EMAIL}', hostVars, false, true)).toBe('{NOPE} john');
  });
});

// Same table as TestExpandHostRemarkDisplayGoldenVectors in internal/sub —
// the panel preview and the subscription's display path must agree.
describe('expandHostRemarkDisplay golden vectors', () => {
  const email = 'john@example.com';
  const uuid = '3f2a9c1b-aaaa-bbbb-cccc-1234567890ab';
  const vectors: Array<{
    name: string;
    remark: string;
    ctx: HostRemarkDisplayContext;
    want: string;
  }> = [
    { name: 'plain label keeps spaces and pipes', remark: 'A | B', ctx: {}, want: 'A | B' },
    {
      name: 'single-brace alias, display trims around the pipe',
      remark: '{EMAIL} | DE',
      ctx: { email },
      want: 'john@example.com|DE',
    },
    { name: 'unknown token drops the segment', remark: '{{NOPE}}', ctx: { email }, want: '' },
    {
      name: 'HOST self-reference drops the segment',
      remark: 'A{{HOST}}B',
      ctx: { email },
      want: '',
    },
    {
      name: 'missing identity elides the hyphen',
      remark: '{{INBOUND}}-{{COMMENT}}',
      ctx: { email },
      want: 'DE',
    },
    {
      name: 'usage tokens stripped, identity kept',
      remark: '{{EMAIL}} 📊{{TRAFFIC_LEFT}}',
      ctx: { email },
      want: 'john@example.com',
    },
    {
      name: 'usage-only segment drops',
      remark: '📊{{TRAFFIC_LEFT}}|{{EMAIL}}',
      ctx: { email },
      want: 'john@example.com',
    },
    {
      name: 'connection-only segment drops',
      remark: '{{PROTOCOL}}|{{EMAIL}}',
      ctx: { email },
      want: 'john@example.com',
    },
    {
      name: 'creation timestamp',
      remark: '{{CREATED_UNIX}}',
      ctx: { email, createdAt: 1700000000000 },
      want: '1700000000',
    },
    { name: 'unicode plus alias', remark: '🌐{EMAIL}', ctx: { email }, want: '🌐john@example.com' },
    {
      name: 'expanded values are not re-scanned',
      remark: '{{EMAIL}}',
      ctx: { email: 'a{B}|{{Y}}' },
      want: 'a{B}|{{Y}}',
    },
    {
      name: 'short id and sub id',
      remark: '{{SHORT_ID}}/{{SUB_ID}}',
      ctx: { email, uuid, subId: 'subABC' },
      want: '3f2a9c1b/subABC',
    },
    { name: 'missing reset day drops', remark: '{{RESET_DAY}}', ctx: { email }, want: '' },
    { name: 'reset days present', remark: '{{RESET_DAYS}}', ctx: { email, reset: 30 }, want: '30' },
    {
      name: 'prototype key stays literal',
      remark: '{constructor} {EMAIL}',
      ctx: { email },
      want: '{constructor} john@example.com',
    },
    {
      name: '__proto__ key stays literal',
      remark: '{__proto__}|{{EMAIL}}',
      ctx: { email },
      want: '{__proto__}|john@example.com',
    },
    {
      name: 'unknown single-brace literal kept',
      remark: '{NOPE} {EMAIL}',
      ctx: { email },
      want: '{NOPE} john@example.com',
    },
  ];

  it('matches the Go display path on every vector', () => {
    for (const v of vectors) {
      expect(expandHostRemarkDisplay(v.remark, v.ctx, 'DE'), v.name).toBe(v.want);
    }
  });
});

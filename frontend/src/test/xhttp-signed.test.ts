import { describe, expect, it } from 'vitest';

import { XHttpXmuxSchema, XMUX_KEEP_ALIVE_SECONDS } from '@/schemas/protocols/stream/xhttp';

describe('XHttpXmuxSchema signed keep-alive', () => {
  it.each([-1, -2, 0, 30, XMUX_KEEP_ALIVE_SECONDS, -XMUX_KEEP_ALIVE_SECONDS])(
    'accepts %d seconds',
    (value) => {
      expect(XHttpXmuxSchema.parse({ hKeepAlivePeriod: value }).hKeepAlivePeriod).toBe(value);
    },
  );

  it.each([XMUX_KEEP_ALIVE_SECONDS + 1, -XMUX_KEEP_ALIVE_SECONDS - 1, 1.5])(
    'rejects %d',
    (value) => {
      expect(XHttpXmuxSchema.safeParse({ hKeepAlivePeriod: value }).success).toBe(false);
    },
  );

  it('retains optionality and accepts an empty XMUX object', () => {
    expect(XHttpXmuxSchema.parse({}).hKeepAlivePeriod).toBeUndefined();
  });
});

import { describe, expect, it } from 'vitest';

import { togglePayload, toWirePayload } from '@/api/queries/useSubBalancerMutations';
import {
  MAX_OBSERVATORY_SAMPLING,
  SubBalancerFormSchema,
  SubBalancerListSchema,
  SubBalancerSchema,
  normalizeObservatoryOverride,
  type SubBalancer,
  type SubBalancerFormValues,
} from '@/schemas/subBalancer';
import { Msg } from '@/utils';
import { parseMsg } from '@/utils/zodValidate';

const OBSERVATORY = { destination: 'http://own.example/204', interval: '2m', sampling: 3 };
const WEIGHTS = { 2: 0.25 };

function form(overrides: Partial<SubBalancerFormValues>): SubBalancerFormValues {
  return {
    remark: 'probe',
    strategy: 'random',
    inboundIds: [1, 2],
    sortOrder: 1,
    enabled: true,
    ...overrides,
  };
}

function stored(overrides: Partial<SubBalancer>): SubBalancer {
  return {
    id: 7,
    remark: 'probe',
    strategy: 'random',
    inboundIds: [1, 2],
    sortOrder: 1,
    enabled: true,
    ...overrides,
  };
}

describe('toWirePayload', () => {
  // The server replaces the whole row on update, so every key the values
  // carry must reach the wire on its own, whatever the others are.
  it.each([
    {
      name: 'leastLoad with weights and override',
      values: form({ strategy: 'leastLoad', memberWeights: WEIGHTS, observatory: OBSERVATORY }),
      memberWeights: JSON.stringify(WEIGHTS),
      observatory: JSON.stringify(OBSERVATORY),
    },
    {
      name: 'leastPing with override and no weights',
      values: form({ strategy: 'leastPing', observatory: OBSERVATORY }),
      memberWeights: undefined,
      observatory: JSON.stringify(OBSERVATORY),
    },
    {
      name: 'leastLoad with weights only',
      values: form({ strategy: 'leastLoad', memberWeights: WEIGHTS }),
      memberWeights: JSON.stringify(WEIGHTS),
      observatory: undefined,
    },
    {
      name: 'leastLoad with override only',
      values: form({ strategy: 'leastLoad', observatory: OBSERVATORY }),
      memberWeights: undefined,
      observatory: JSON.stringify(OBSERVATORY),
    },
    {
      name: 'leastPing with neither',
      values: form({ strategy: 'leastPing' }),
      memberWeights: undefined,
      observatory: undefined,
    },
  ])('$name', ({ values, memberWeights, observatory }) => {
    expect(toWirePayload(values)).toEqual({
      remark: 'probe',
      strategy: values.strategy,
      inboundIds: [1, 2],
      sortOrder: 1,
      enabled: true,
      memberWeights,
      observatory,
    });
  });

  it.each([
    {
      name: 'random',
      values: form({ memberWeights: WEIGHTS, observatory: OBSERVATORY }),
    },
    {
      name: 'roundRobin',
      values: form({ strategy: 'roundRobin', memberWeights: WEIGHTS, observatory: OBSERVATORY }),
    },
  ])('drops both keys for $name even when the values carry them', ({ values }) => {
    const wire = toWirePayload(values);
    expect(wire).not.toHaveProperty('memberWeights');
    expect(wire).not.toHaveProperty('observatory');
  });

  it('sends no observatory key when the override is off', () => {
    const wire = toWirePayload(form({ strategy: 'leastLoad', observatory: undefined }));
    expect(wire).not.toHaveProperty('observatory');
  });

  it('sends no memberWeights key for empty weights', () => {
    const wire = toWirePayload(form({ strategy: 'leastLoad', memberWeights: {} }));
    expect(wire).not.toHaveProperty('memberWeights');
  });

  // Trim and drop empty/zero members at the wire boundary: absent = inherit.
  it('trims text fields and drops empty or zero members', () => {
    const wire = toWirePayload(
      form({
        strategy: 'leastPing',
        observatory: {
          destination: '  http://own.example/204  ',
          interval: ' 2m ',
          sampling: 0,
        },
      }),
    );
    expect(wire.observatory).toBe(
      JSON.stringify({ destination: 'http://own.example/204', interval: '2m' }),
    );
  });

  it('sends no observatory key when every member is blank or zero', () => {
    const wire = toWirePayload(
      form({
        strategy: 'leastLoad',
        observatory: { destination: '   ', interval: '', sampling: 0 },
      }),
    );
    expect(wire).not.toHaveProperty('observatory');
  });
});

describe('normalizeObservatoryOverride', () => {
  it('returns undefined for all-empty members', () => {
    expect(normalizeObservatoryOverride({ destination: ' ', interval: '', sampling: 0 })).toBe(
      undefined,
    );
    expect(normalizeObservatoryOverride(null)).toBe(undefined);
  });

  it('keeps a non-zero sampling and trims text', () => {
    expect(normalizeObservatoryOverride({ destination: ' http://x ', sampling: 4 })).toEqual({
      destination: 'http://x',
      sampling: 4,
    });
  });
});

describe('togglePayload', () => {
  it('keeps the override and the weights of a leastLoad balancer and flips enabled', () => {
    const balancer = stored({
      strategy: 'leastLoad',
      memberWeights: WEIGHTS,
      observatory: OBSERVATORY,
    });
    expect(toWirePayload(togglePayload(balancer))).toEqual({
      remark: 'probe',
      strategy: 'leastLoad',
      inboundIds: [1, 2],
      sortOrder: 1,
      enabled: false,
      memberWeights: JSON.stringify(WEIGHTS),
      observatory: JSON.stringify(OBSERVATORY),
    });
  });

  it('turns stored nulls into absent wire keys', () => {
    const wire = toWirePayload(togglePayload(stored({ memberWeights: null, observatory: null })));
    expect(wire).not.toHaveProperty('memberWeights');
    expect(wire).not.toHaveProperty('observatory');
  });

  // 0 is the backend inherit sentinel; it must not be sent back as a member.
  it('drops stored inherit sampling and empty members on toggle', () => {
    const balancer = stored({
      strategy: 'leastPing',
      observatory: { destination: 'http://own.example/204', sampling: 0 },
    });
    expect(toWirePayload(togglePayload(balancer)).observatory).toBe(
      JSON.stringify({ destination: 'http://own.example/204' }),
    );
  });

  // An invalid stored override is preserved verbatim so a toggle never silently
  // wipes data the operator still has to fix in the edit form.
  it('preserves invalid stored override members on toggle', () => {
    const balancer = stored({
      strategy: 'leastPing',
      observatory: { destination: 'not-a-url', interval: '5s', sampling: -5 },
    });
    expect(toWirePayload(togglePayload(balancer)).observatory).toBe(
      JSON.stringify({ destination: 'not-a-url', interval: '5s', sampling: -5 }),
    );
  });
});

describe('SubBalancerSchema read side', () => {
  // Read schema is structural only: an invalid stored override must parse and
  // stay intact, so the list renders and the edit form can show and fix it.
  it.each([
    { destination: 'not-a-url' },
    { interval: '5s' },
    { interval: 'soon' },
    { sampling: -5 },
    { sampling: 2 ** 31 },
    { destination: 'not-a-url', interval: 'soon', sampling: -5 },
  ])('accepts a stored invalid override %j', (observatory) => {
    const balancer = stored({ strategy: 'leastPing', observatory });
    const parsed = SubBalancerSchema.safeParse(balancer);
    expect(parsed.success).toBe(true);
    if (parsed.success) expect(parsed.data.observatory).toEqual(observatory);
  });

  it('keeps invalid stored values through parseMsg instead of falling back raw', () => {
    const observatory = { destination: 'not-a-url', interval: '5s', sampling: -5 };
    const msg = new Msg(true, '', [stored({ strategy: 'leastLoad', observatory })]);
    const parsed = parseMsg(msg, SubBalancerListSchema, 'sub-balancers');
    expect(parsed.obj?.[0]?.observatory).toEqual(observatory);
  });

  it('accepts null or absent observatory members as inherit', () => {
    expect(SubBalancerSchema.safeParse(stored({ observatory: null })).success).toBe(true);
    expect(
      SubBalancerSchema.safeParse(stored({ observatory: { sampling: null, interval: null } }))
        .success,
    ).toBe(true);
  });
});

describe('SubBalancerFormSchema write side', () => {
  const withObservatory = (observatory: SubBalancerFormValues['observatory']) =>
    form({ strategy: 'leastPing', observatory });

  it('trims destination and interval', () => {
    const parsed = SubBalancerFormSchema.safeParse(
      withObservatory({ destination: ' https://probe.example/204 ', interval: ' 2m ' }),
    );
    expect(parsed.success).toBe(true);
    if (parsed.success) {
      expect(parsed.data.observatory).toEqual({
        destination: 'https://probe.example/204',
        interval: '2m',
      });
    }
  });

  it('keeps an empty member valid: it means the panel value', () => {
    expect(SubBalancerFormSchema.safeParse(withObservatory({ destination: '' })).success).toBe(
      true,
    );
  });

  // Only structural whitespace checks live on the frontend; the backend owns
  // URL and Go-duration validation.
  it.each(['https://ho st', ' http://bad url'])('rejects destination %j', (destination) => {
    const parsed = SubBalancerFormSchema.safeParse(withObservatory({ destination }));
    expect(parsed.success).toBe(false);
    if (!parsed.success) {
      expect(parsed.error.issues.map((issue) => issue.path.join('.'))).toContain(
        'observatory.destination',
      );
    }
  });

  it.each(['1m 30s', ' 2 m ', 'not a duration'])('rejects interval %j', (interval) => {
    const parsed = SubBalancerFormSchema.safeParse(withObservatory({ interval }));
    expect(parsed.success).toBe(false);
    if (!parsed.success) {
      expect(parsed.error.issues.map((issue) => issue.path.join('.'))).toContain(
        'observatory.interval',
      );
    }
  });

  // The canonical validator is Go's time.ParseDuration on the backend.
  it.each(['60s', '1m0s', '1h', '30s'])(
    'passes %s through for the backend to validate',
    (interval) => {
      expect(SubBalancerFormSchema.safeParse(withObservatory({ interval })).success).toBe(true);
    },
  );

  it('accepts one to MAX sampling and rejects out-of-range values', () => {
    for (const sampling of [1, MAX_OBSERVATORY_SAMPLING]) {
      expect(SubBalancerFormSchema.safeParse(withObservatory({ sampling })).success).toBe(true);
    }
    for (const sampling of [0, -1, 1.5, MAX_OBSERVATORY_SAMPLING + 1, 2 ** 31]) {
      const parsed = SubBalancerFormSchema.safeParse(withObservatory({ sampling }));
      expect(parsed.success).toBe(false);
      if (!parsed.success) {
        expect(parsed.error.issues.map((issue) => issue.path.join('.'))).toContain(
          'observatory.sampling',
        );
      }
    }
  });

  it('accepts a cleared sampling field (InputNumber null)', () => {
    expect(
      SubBalancerFormSchema.safeParse(withObservatory({ destination: 'http://x', sampling: null }))
        .success,
    ).toBe(true);
  });
});

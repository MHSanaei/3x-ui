import { describe, expect, it } from 'vitest';

import { togglePayload, toWirePayload } from '@/api/queries/useSubBalancerMutations';
import {
  MAX_OBSERVATORY_SAMPLING,
  SubBalancerSchema,
  SubBalancerFormSchema,
  type SubBalancer,
  type SubBalancerFormValues,
} from '@/schemas/subBalancer';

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
});

describe('SubBalancerFormSchema observatory destination', () => {
  const withDestination = (destination: string) =>
    form({ strategy: 'leastPing', observatory: { destination } });

  it.each([
    'https://probe.example/204',
    'http://probe.example',
    'HTTPS://Probe.Example/204',
    'http://127.0.0.1:8080/generate_204',
    ' https://probe.example/204 ',
  ])('accepts %s', (destination) => {
    expect(SubBalancerFormSchema.safeParse(withDestination(destination)).success).toBe(true);
  });

  // The same forms the Go side's strict ValidProbeURL rejects on write.
  it.each([
    'probe.example/204',
    '/generate_204',
    'ftp://probe.example/204',
    'http:opaque',
    'https:///generate_204',
    'http://',
    'https://ho st',
  ])('rejects %s', (destination) => {
    const parsed = SubBalancerFormSchema.safeParse(withDestination(destination));
    expect(parsed.success).toBe(false);
    if (!parsed.success) {
      expect(parsed.error.issues.map((issue) => issue.path.join('.'))).toContain(
        'observatory.destination',
      );
    }
  });

  it('keeps an empty member valid: it means the panel value', () => {
    expect(SubBalancerFormSchema.safeParse(withDestination('')).success).toBe(true);
  });
});

describe('SubBalancerFormSchema observatory interval', () => {
  const withInterval = (interval: string) =>
    form({ strategy: 'leastPing', observatory: { interval } });

  it.each(['60s', '1m', '1m0s', '90s', '0.5h'])('accepts %s', (interval) => {
    expect(SubBalancerFormSchema.safeParse(withInterval(interval)).success).toBe(true);
  });

  it.each(['59s', '30s', '1min', '10'])('rejects %s', (interval) => {
    const parsed = SubBalancerFormSchema.safeParse(withInterval(interval));
    expect(parsed.success).toBe(false);
    if (!parsed.success) {
      expect(parsed.error.issues.map((issue) => issue.path.join('.'))).toContain(
        'observatory.interval',
      );
    }
  });
});

describe('SubBalancerFormSchema sampling', () => {
  const withSampling = (sampling: number) =>
    form({ strategy: 'leastPing', observatory: { sampling } });

  it.each([1, MAX_OBSERVATORY_SAMPLING])('accepts %s', (sampling) => {
    expect(SubBalancerFormSchema.safeParse(withSampling(sampling)).success).toBe(true);
  });
  it.each([1, MAX_OBSERVATORY_SAMPLING, MAX_OBSERVATORY_SAMPLING + 1, 2 ** 31])(
    'parses a stored row carrying %s',
    (sampling) => {
      expect(
        SubBalancerSchema.safeParse(stored({ strategy: 'leastPing', observatory: { sampling } }))
          .success,
      ).toBe(true);
    },
  );

  it.each([0, -1, 1.5, MAX_OBSERVATORY_SAMPLING + 1, 2 ** 31])('rejects %s', (sampling) => {
    // An oversized count stored before the cap existed must still list.
    if (sampling > MAX_OBSERVATORY_SAMPLING) {
      expect(
        SubBalancerSchema.safeParse(stored({ strategy: 'leastPing', observatory: { sampling } }))
          .success,
      ).toBe(true);
    }
    const parsed = SubBalancerFormSchema.safeParse(withSampling(sampling));
    expect(parsed.success).toBe(false);
    if (!parsed.success) {
      expect(parsed.error.issues.map((issue) => issue.path.join('.'))).toContain(
        'observatory.sampling',
      );
    }
  });
});

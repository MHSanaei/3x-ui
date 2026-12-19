import { describe, it, expect } from 'vitest';
import { AllSettingSchema } from '@/schemas/setting';
import { AllSetting } from '@/models/setting';

describe('subShowUsageOnAllLinks', () => {
  it('defaults to false on AllSetting', () => {
    expect(new AllSetting().subShowUsageOnAllLinks).toBe(false);
  });

  it('accepts boolean values in the settings schema', () => {
    for (const v of [true, false]) {
      expect(AllSettingSchema.safeParse({ subShowUsageOnAllLinks: v }).success).toBe(true);
    }
  });

  it('rejects non-boolean values', () => {
    for (const v of ['true', 1, null]) {
      expect(AllSettingSchema.safeParse({ subShowUsageOnAllLinks: v }).success).toBe(false);
    }
  });
});

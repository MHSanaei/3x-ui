import { describe, it, expect } from 'vitest';
import { AllSettingSchema } from '@/schemas/setting';
import { AllSetting } from '@/models/setting';

describe('subPageEnable', () => {
  it('defaults to true on AllSetting', () => {
    expect(new AllSetting().subPageEnable).toBe(true);
  });

  it('accepts boolean values in the settings schema', () => {
    for (const v of [true, false]) {
      expect(AllSettingSchema.safeParse({ subPageEnable: v }).success).toBe(true);
    }
  });

  it('rejects non-boolean values', () => {
    for (const v of ['true', 1, null]) {
      expect(AllSettingSchema.safeParse({ subPageEnable: v }).success).toBe(false);
    }
  });
});

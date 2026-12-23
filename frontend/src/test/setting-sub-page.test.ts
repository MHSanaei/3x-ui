import { describe, it, expect } from 'vitest';
import { AllSettingSchema } from '@/schemas/setting';
import { AllSetting } from '@/models/setting';

describe('subPageEnable', () => {
  it('defaults to true on AllSetting', () => {
    expect(new AllSetting().subPageEnable).toBe(true);
  });

  it('keeps an explicit false through cloning and JSON round-trip', () => {
    const original = new AllSetting({ subPageEnable: false });
    expect(original.subPageEnable).toBe(false);

    const cloned = new AllSetting({ ...original });
    expect(cloned.subPageEnable).toBe(false);

    const reloaded = new AllSetting(JSON.parse(JSON.stringify(original)));
    expect(reloaded.subPageEnable).toBe(false);

    const parsed = AllSettingSchema.parse(reloaded);
    expect(parsed.subPageEnable).toBe(false);
  });

  it('accepts boolean values and omits the legacy optional field in the settings schema', () => {
    for (const v of [true, false]) {
      expect(AllSettingSchema.safeParse({ subPageEnable: v }).success).toBe(true);
      expect(AllSettingSchema.parse({ subPageEnable: v }).subPageEnable).toBe(v);
    }
    const legacy = AllSettingSchema.safeParse({ subEnable: true });
    expect(legacy.success).toBe(true);
    expect(legacy.success && legacy.data.subPageEnable).toBeUndefined();
  });

  it('rejects non-boolean values', () => {
    for (const v of ['true', 1, null]) {
      expect(AllSettingSchema.safeParse({ subPageEnable: v }).success).toBe(false);
    }
  });
});

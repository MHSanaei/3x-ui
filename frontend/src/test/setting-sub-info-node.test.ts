import { describe, it, expect } from 'vitest';
import { AllSettingSchema } from '@/schemas/setting';

describe('subInfoNode settings', () => {
  it('rejects invalid types', () => {
    expect(AllSettingSchema.safeParse({ subInfoNodeEnable: 'true' }).success).toBe(false);
  });
});

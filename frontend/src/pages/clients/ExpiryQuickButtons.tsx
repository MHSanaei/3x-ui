import { useTranslation } from 'react-i18next';
import { Button } from 'antd';
import dayjs from 'dayjs';
import type { Dayjs } from 'dayjs';

import type { CalendarKind } from '@/utils';
import { addExpiryMonths } from '@/lib/date/addExpiryMonths';

export function ExpiryQuickButtons({
  value,
  onChange,
  calendar = 'gregorian',
}: {
  value: Dayjs | null;
  onChange: (next: Dayjs | null) => void;
  calendar?: CalendarKind;
}) {
  const { t } = useTranslation();
  const set = (months: number) => onChange(addExpiryMonths(value ?? dayjs(), months, calendar));

  return (
    <div className="client-expiry-quick">
      <Button size="small" type="text" className="client-expiry-quick-btn" onClick={() => set(1)}>
        +1 {t('month')}
      </Button>
      <Button size="small" type="text" className="client-expiry-quick-btn" onClick={() => set(3)}>
        +3 {t('months')}
      </Button>
    </div>
  );
}

import { Select } from 'antd';
import { useTranslation } from 'react-i18next';

export const OVERVIEW_RANGES = [2, 5, 30, 60, 360, 720] as const;
export type OverviewRange = (typeof OVERVIEW_RANGES)[number];

interface OverviewRangeSelectProps {
  value: OverviewRange;
  onChange: (value: OverviewRange) => void;
}

const OPTIONS = OVERVIEW_RANGES.map((value) => ({
  value,
  label: value < 60 ? String(value) + 'm' : String(value / 60) + 'h',
}));

export default function OverviewRangeSelect({ value, onChange }: OverviewRangeSelectProps) {
  const { t } = useTranslation();

  const label = t('pages.index.timeRange');
  return (
    <span className="ov-range-control">
      <span aria-hidden>{label}</span>
      <Select<OverviewRange>
        aria-label={label}
        className="ov-range-select"
        size="small"
        value={value}
        options={OPTIONS}
        virtual={false}
        onChange={(next) => onChange(next)}
      />
    </span>
  );
}

import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Checkbox, Dropdown } from 'antd';
import type { MenuProps } from 'antd';
import { ColumnWidthOutlined, TableOutlined } from '@ant-design/icons';

import type { ClientColumnOption, HideableClientColumn } from './columnVisibility';

const RESET_WIDTHS_KEY = '__resetWidths__';

interface ClientColumnPickerProps {
  options: ClientColumnOption[];
  hidden: HideableClientColumn[];
  onChange: (hidden: HideableClientColumn[]) => void;
  hasCustomWidths?: boolean;
  onResetWidths?: () => void;
}

export default function ClientColumnPicker({
  options,
  hidden,
  onChange,
  hasCustomWidths = false,
  onResetWidths,
}: ClientColumnPickerProps) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);

  const toggle = (key: string) => {
    if (key === RESET_WIDTHS_KEY) {
      onResetWidths?.();
      setOpen(false);
      return;
    }
    const option = options.find((o) => o.key === key);
    if (!option) return;
    onChange(
      hidden.includes(option.key)
        ? hidden.filter((k) => k !== option.key)
        : [...hidden, option.key],
    );
  };

  const items: NonNullable<MenuProps['items']> = options.map((o) => ({
    key: o.key,
    label: (
      <Checkbox checked={!hidden.includes(o.key)} tabIndex={-1} className="column-picker-check">
        {o.label}
      </Checkbox>
    ),
  }));

  if (hasCustomWidths && onResetWidths) {
    items.push(
      { type: 'divider' },
      {
        key: RESET_WIDTHS_KEY,
        icon: <ColumnWidthOutlined aria-hidden />,
        label: t('pages.clients.resetColumnWidths'),
      },
    );
  }

  return (
    <Dropdown
      trigger={['click']}
      open={open}
      autoFocus
      // Ticking a column must not close the menu; only the trigger or an outside click does.
      onOpenChange={(next, info) => {
        if (next || info.source === 'trigger') setOpen(next);
      }}
      menu={{
        items,
        onClick: ({ key }) => toggle(key),
      }}
    >
      <Button icon={<TableOutlined aria-hidden />} aria-haspopup="menu" aria-expanded={open}>
        {t('pages.clients.columns')}
      </Button>
    </Dropdown>
  );
}

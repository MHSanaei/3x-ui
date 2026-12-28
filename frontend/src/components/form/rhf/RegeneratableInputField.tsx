import { useId } from 'react';
import type { ReactNode } from 'react';
import { useFormContext } from 'react-hook-form';
import { useTranslation } from 'react-i18next';
import { Button, Form, Input, Space, Tooltip } from 'antd';
import { ReloadOutlined } from '@ant-design/icons';

import { FormField } from './FormField';
import { toDotted, type FieldName } from './toDotted';

type RegenerateAction =
  | { onGenerate: () => string; onRegenerate?: never }
  | { onRegenerate: () => void; onGenerate?: never };

export type RegeneratableInputFieldProps = {
  name: FieldName;
  label: ReactNode;
  tooltip?: ReactNode;
  regenerateTooltip?: ReactNode;
  placeholder?: string;
} & RegenerateAction;

export function RegeneratableInputField({
  name,
  label,
  tooltip,
  regenerateTooltip,
  placeholder,
  onGenerate,
  onRegenerate,
}: RegeneratableInputFieldProps) {
  const { t } = useTranslation();
  const { setValue } = useFormContext();
  const uid = useId();
  const inputId = `${uid}-input`;
  const hintId = `${uid}-hint`;

  const handleRegenerate = () => {
    if (onRegenerate) {
      onRegenerate();
    } else if (onGenerate) {
      setValue(toDotted(name), onGenerate(), { shouldDirty: true });
    }
  };

  const button = (
    <Button
      aria-label={t('regenerate')}
      icon={<ReloadOutlined aria-hidden />}
      onClick={handleRegenerate}
    />
  );

  return (
    <Form.Item htmlFor={inputId} label={label} tooltip={tooltip}>
      <Space.Compact block style={{ display: 'flex' }}>
        <FormField name={name} noStyle>
          <Input
            id={inputId}
            aria-describedby={tooltip ? hintId : undefined}
            placeholder={placeholder}
            style={{ flex: 1 }}
          />
        </FormField>
        {regenerateTooltip ? <Tooltip title={regenerateTooltip}>{button}</Tooltip> : button}
      </Space.Compact>
      {tooltip && (
        <span id={hintId} hidden>
          {tooltip}
        </span>
      )}
    </Form.Item>
  );
}

export default RegeneratableInputField;

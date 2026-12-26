import { useRef } from 'react';
import { Button, Input, Popover, Tooltip } from 'antd';
import type { InputRef } from 'antd';
import type { TextAreaRef } from 'antd/es/input/TextArea';
import { CodeOutlined } from '@ant-design/icons';
import { useTranslation } from 'react-i18next';

import {
  hasRemarkTokens,
  previewRemark,
  REMARK_VARIABLES,
  SUBSCRIPTION_METADATA_VARIABLES,
  wrapToken,
  type RemarkVar,
} from '@/lib/remark/remarkVariables';
import RemarkVarPicker from './RemarkVarPicker';

interface RemarkTemplateFieldProps {
  // Injected by antd Form.Item:
  value?: string;
  onChange?: (value: string) => void;
  maxLength?: number;
  placeholder?: string;
  multiline?: boolean;
  rows?: number;
  metadataOnly?: boolean;
  variables?: RemarkVar[];
  /** Preview and detect {TOKEN} single-brace aliases (Host remarks). */
  singleBraceAliases?: boolean;
  id?: string;
  'aria-label'?: string;
  'aria-labelledby'?: string;
}

/**
 * RemarkTemplateField is a text input augmented with a {{VAR}} template picker
 * (insert-at-caret) and a live, sample-based preview of the expanded result.
 * Used for subscription text fields that support Remark Template variables.
 */
export default function RemarkTemplateField({
  value = '',
  onChange,
  maxLength,
  placeholder,
  multiline = false,
  rows,
  metadataOnly = false,
  variables: customVariables,
  singleBraceAliases = false,
  id,
  'aria-label': ariaLabel,
  'aria-labelledby': ariaLabelledBy,
}: RemarkTemplateFieldProps) {
  const { t } = useTranslation();
  const inputRef = useRef<InputRef>(null);
  const textAreaRef = useRef<TextAreaRef>(null);
  const pickerVariables =
    customVariables ?? (metadataOnly ? SUBSCRIPTION_METADATA_VARIABLES : undefined);
  const previewVariables =
    customVariables ?? (metadataOnly ? SUBSCRIPTION_METADATA_VARIABLES : REMARK_VARIABLES);

  function getTextElement() {
    if (multiline) {
      return textAreaRef.current?.resizableTextArea?.textArea ?? null;
    }
    return inputRef.current?.input ?? null;
  }

  function insertToken(token: string) {
    const el = getTextElement();
    const start = el?.selectionStart ?? value.length;
    const end = el?.selectionEnd ?? value.length;
    const insert = wrapToken(token);
    const next = value.slice(0, start) + insert + value.slice(end);
    onChange?.(maxLength ? next.slice(0, maxLength) : next);
    const caret = start + insert.length;
    // The controlled value updates next render; restore the caret after it.
    requestAnimationFrame(() => {
      el?.focus();
      el?.setSelectionRange(caret, caret);
    });
  }

  const pickerButton = (
    <Popover
      content={<RemarkVarPicker onPick={insertToken} variables={pickerVariables} />}
      trigger="click"
      placement="bottomRight"
      title={t('pages.hosts.remarkVars.title')}
    >
      <Tooltip title={t('pages.hosts.remarkVars.title')}>
        <Button
          type="text"
          size="small"
          icon={<CodeOutlined aria-hidden />}
          aria-label={t('pages.hosts.remarkVars.title')}
          style={{ marginInlineEnd: -7 }}
        />
      </Tooltip>
    </Popover>
  );

  return (
    <div>
      {multiline ? (
        <div style={{ display: 'flex', gap: 8, alignItems: 'flex-start' }}>
          <Input.TextArea
            ref={textAreaRef}
            id={id}
            aria-label={ariaLabel}
            aria-labelledby={ariaLabelledBy}
            value={value}
            maxLength={maxLength}
            placeholder={placeholder}
            rows={rows}
            onChange={(e) => onChange?.(e.target.value)}
          />
          {pickerButton}
        </div>
      ) : (
        <Input
          ref={inputRef}
          id={id}
          aria-label={ariaLabel}
          aria-labelledby={ariaLabelledBy}
          value={value}
          maxLength={maxLength}
          placeholder={placeholder}
          onChange={(e) => onChange?.(e.target.value)}
          suffix={pickerButton}
        />
      )}
      {hasRemarkTokens(value, singleBraceAliases) && (
        <div style={{ fontSize: 12, marginTop: 4, opacity: 0.7 }}>
          {t('pages.hosts.remarkVars.preview')}:{' '}
          <span style={{ fontFamily: 'monospace' }}>
            {previewRemark(value, previewVariables, metadataOnly, singleBraceAliases) || '—'}
          </span>
        </div>
      )}
    </div>
  );
}

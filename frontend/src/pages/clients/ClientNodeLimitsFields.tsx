import { useMemo } from 'react';
import { Button, Form, InputNumber, Select, Tooltip, Typography } from 'antd';
import { DeleteOutlined, PlusOutlined } from '@ant-design/icons';
import { useFieldArray, useFormContext, useWatch } from 'react-hook-form';
import { useTranslation } from 'react-i18next';

import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { NodeLimitTotalSchema, type NodeLimitsFormValues } from '@/schemas/node-limit';
import type { NodeRecord } from '@/schemas/node';
import { SizeFormatter } from '@/utils';

const toGB = (bytes: unknown) =>
  Math.round(((Number(bytes) || 0) / SizeFormatter.ONE_GB) * 100) / 100;
const toBytes = (gb: unknown) => Math.round((Number(gb) || 0) * SizeFormatter.ONE_GB);

export default function ClientNodeLimitsFields({ nodes }: { nodes: NodeRecord[] }) {
  const { t } = useTranslation();
  const { control, clearErrors } = useFormContext<NodeLimitsFormValues>();
  const { fields, append, remove } = useFieldArray({ control, name: 'nodeLimits' });
  const rows = useWatch({ control, name: 'nodeLimits' });
  const taken = new Set(rows.map((row) => row.nodeId));
  const names = useMemo(
    () => new Map(nodes.map((node) => [node.id, node.name || `#${node.id}`])),
    [nodes],
  );
  const free = [...names.keys()].filter((id) => !taken.has(id));

  return (
    <Form.Item label={t('pages.clients.nodeLimits')} tooltip={t('pages.clients.nodeLimitsDesc')}>
      {fields.map((field, index) => {
        const row = rows[index] ?? field;
        const name = names.get(row.nodeId) ?? `#${row.nodeId}`;
        return (
          <div key={field.id} className="node-limit-row">
            <FormField name={`nodeLimits.${index}.nodeId`} className="node-limit-node">
              <Select
                aria-label={`${name}: ${t('pages.inbounds.node')}`}
                // Usage belongs to the node, so a stored limit stays with it.
                disabled={row.stored}
                options={[row.nodeId, ...free].map((id) => ({
                  value: id,
                  label: names.get(id) ?? `#${id}`,
                }))}
              />
            </FormField>
            <FormField
              name={`nodeLimits.${index}.total`}
              className="node-limit-total"
              transform={{ input: toGB, output: toBytes }}
              rules={{ validate: rhfZodValidate(NodeLimitTotalSchema) }}
              // The form validates on save only, so a corrected value would keep the old message.
              onAfterChange={() => clearErrors(`nodeLimits.${index}.total`)}
            >
              <InputNumber
                aria-label={`${name}: ${t('pages.clients.totalGB')}`}
                min={0}
                style={{ width: '100%' }}
              />
            </FormField>
            <Typography.Text type="secondary" className="node-limit-used">
              {`${SizeFormatter.sizeFormat(row.used)} / ${SizeFormatter.sizeFormat(row.total)}`}
            </Typography.Text>
            <Tooltip title={t('delete')}>
              <Button
                aria-label={`${name}: ${t('delete')}`}
                danger
                icon={<DeleteOutlined aria-hidden />}
                onClick={() => remove(index)}
              />
            </Tooltip>
          </div>
        );
      })}
      <Button
        icon={<PlusOutlined aria-hidden />}
        disabled={free.length === 0}
        onClick={() => append({ nodeId: free[0]!, total: 0, used: 0, stored: false })}
      >
        {t('pages.clients.addNodeLimit')}
      </Button>
    </Form.Item>
  );
}

import { useId, useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Button,
  Checkbox,
  Col,
  DatePicker,
  Drawer,
  Form,
  InputNumber,
  Radio,
  Row,
  Select,
  Space,
  Typography,
} from 'antd';
import dayjs from 'dayjs';
import type { Dayjs } from 'dayjs';

import { selectTagRender } from '@/components/form';
import type { InboundOption } from '@/hooks/useClients';
import type { NodeRecord } from '@/schemas/node';
import { formatInboundLabel } from '@/lib/inbounds/label';
import { emptyFilters, type ClientFilters } from './filters';

interface FilterDrawerProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  filters: ClientFilters;
  onChange: (next: ClientFilters) => void;
  inbounds: InboundOption[];
  protocols: string[];
  groups: string[];
  nodes: NodeRecord[];
}

const BUCKET_KEYS = ['active', 'expiring', 'depleted', 'deactive', 'online'] as const;

export default function FilterDrawer({
  open,
  onOpenChange,
  filters,
  onChange,
  inbounds,
  protocols,
  groups,
  nodes,
}: FilterDrawerProps) {
  const { t } = useTranslation();
  const uid = useId();

  function patch<K extends keyof ClientFilters>(key: K, value: ClientFilters[K]) {
    onChange({ ...filters, [key]: value });
  }

  const inboundOptions = useMemo(
    () =>
      inbounds.map((ib) => ({
        value: ib.id,
        label: formatInboundLabel(ib.tag, ib.remark, ib.port),
      })),
    [inbounds],
  );

  const protocolOptions = useMemo(
    () => protocols.map((p) => ({ value: p, label: p })),
    [protocols],
  );

  const groupOptions = useMemo(() => groups.map((g) => ({ value: g, label: g })), [groups]);

  // 0 is the "local panel" sentinel (inbounds without a nodeId) — see
  // ClientFilters.nodeIds (#4997).
  const nodeOptions = useMemo(
    () => [
      { value: 0, label: t('pages.clients.filters.localPanel') },
      ...nodes.map((n) => ({ value: n.id, label: n.name || `#${n.id}` })),
    ],
    [nodes, t],
  );

  const dateRange: [Dayjs | null, Dayjs | null] = [
    filters.expiryFrom ? dayjs(filters.expiryFrom) : null,
    filters.expiryTo ? dayjs(filters.expiryTo) : null,
  ];

  return (
    <Drawer
      title={t('pages.clients.filterTitle')}
      open={open}
      onClose={() => onOpenChange(false)}
      size={420}
      destroyOnHidden
      footer={
        <div style={{ display: 'flex', justifyContent: 'space-between' }}>
          <Button onClick={() => onChange(emptyFilters())} danger>
            {t('pages.clients.clearAllFilters')}
          </Button>
          <Button type="primary" onClick={() => onOpenChange(false)}>
            {t('done')}
          </Button>
        </div>
      }
    >
      <Form layout="vertical">
        <Form.Item label={<Typography.Text strong>{t('status')}</Typography.Text>}>
          <Checkbox.Group value={filters.buckets} onChange={(v) => patch('buckets', v as string[])}>
            <Space orientation="vertical">
              {BUCKET_KEYS.map((k) => (
                <Checkbox key={k} value={k}>
                  {bucketLabel(k, t)}
                </Checkbox>
              ))}
            </Space>
          </Checkbox.Group>
        </Form.Item>

        <Form.Item label={t('pages.inbounds.protocol')} htmlFor={`${uid}-protocols`}>
          <Select
            id={`${uid}-protocols`}
            mode="multiple"
            tagRender={selectTagRender}
            value={filters.protocols}
            onChange={(v) => patch('protocols', v as string[])}
            options={protocolOptions}
            placeholder={t('pages.inbounds.protocol')}
            allowClear
          />
        </Form.Item>

        <Form.Item label={t('pages.clients.attachedInbounds')} htmlFor={`${uid}-inbounds`}>
          <Select
            id={`${uid}-inbounds`}
            mode="multiple"
            tagRender={selectTagRender}
            value={filters.inboundIds}
            onChange={(v) => patch('inboundIds', v as number[])}
            options={inboundOptions}
            placeholder={t('pages.clients.attachedInbounds')}
            allowClear
            showSearch={{ optionFilterProp: 'label' }}
            listHeight={220}
          />
        </Form.Item>

        <Form.Item label={t('pages.clients.source')}>
          <Checkbox.Group
            value={filters.sources}
            onChange={(v) => patch('sources', v as ClientFilters['sources'])}
          >
            <Space orientation="vertical">
              <Checkbox value="relay">{t('pages.clients.sources.relay')}</Checkbox>
              <Checkbox value="inbound">{t('pages.clients.sources.inbound')}</Checkbox>
              <Checkbox value="standalone">{t('pages.clients.sources.standalone')}</Checkbox>
            </Space>
          </Checkbox.Group>
        </Form.Item>

        {nodes.length > 0 && (
          <Form.Item label={t('pages.clients.filters.nodes')} htmlFor={`${uid}-nodes`}>
            <Select
              id={`${uid}-nodes`}
              mode="multiple"
              tagRender={selectTagRender}
              value={filters.nodeIds}
              onChange={(v) => patch('nodeIds', v as number[])}
              options={nodeOptions}
              placeholder={t('pages.clients.filters.nodes')}
              allowClear
              showSearch={{ optionFilterProp: 'label' }}
              listHeight={220}
            />
          </Form.Item>
        )}

        <Form.Item label={t('pages.clients.group')} htmlFor={`${uid}-groups`}>
          <Select
            id={`${uid}-groups`}
            mode="multiple"
            tagRender={selectTagRender}
            value={filters.groups}
            onChange={(v) => patch('groups', v as string[])}
            options={groupOptions}
            placeholder={t('pages.clients.groupPlaceholder')}
            allowClear
            showSearch={{ optionFilterProp: 'label' }}
            listHeight={220}
          />
        </Form.Item>

        <Form.Item label={t('pages.clients.expiryTime')} htmlFor={`${uid}-expiry`}>
          <DatePicker.RangePicker
            id={`${uid}-expiry`}
            value={dateRange}
            onChange={(range) => {
              const from = range?.[0]?.startOf('day').valueOf();
              const to = range?.[1]?.endOf('day').valueOf();
              onChange({ ...filters, expiryFrom: from || undefined, expiryTo: to || undefined });
            }}
            style={{ width: '100%' }}
            allowEmpty={[true, true]}
          />
        </Form.Item>

        <Form.Item label={`${t('pages.clients.traffic')} (GB)`} htmlFor={`${uid}-usage-from`}>
          <Row gutter={8}>
            <Col span={12}>
              <InputNumber
                id={`${uid}-usage-from`}
                value={filters.usageFromGB}
                min={0}
                step={1}
                placeholder={t('from')}
                style={{ width: '100%' }}
                onChange={(v) => patch('usageFromGB', typeof v === 'number' ? v : undefined)}
              />
            </Col>
            <Col span={12}>
              <InputNumber
                aria-label={`${t('pages.clients.traffic')} (GB) ${t('to')}`}
                value={filters.usageToGB}
                min={0}
                step={1}
                placeholder={t('to')}
                style={{ width: '100%' }}
                onChange={(v) => patch('usageToGB', typeof v === 'number' ? v : undefined)}
              />
            </Col>
          </Row>
        </Form.Item>

        <Form.Item label={t('pages.clients.renew')}>
          <Radio.Group
            value={filters.autoRenew}
            onChange={(e) => patch('autoRenew', e.target.value)}
            optionType="button"
            buttonStyle="solid"
            options={[
              { value: '', label: t('all') },
              { value: 'on', label: t('enabled') },
              { value: 'off', label: t('disabled') },
            ]}
          />
        </Form.Item>

        <Form.Item label={t('pages.clients.telegramId')}>
          <Radio.Group
            value={filters.hasTgId}
            onChange={(e) => patch('hasTgId', e.target.value)}
            optionType="button"
            buttonStyle="solid"
            options={[
              { value: '', label: t('all') },
              { value: 'yes', label: t('pages.clients.has') },
              { value: 'no', label: t('pages.clients.hasNot') },
            ]}
          />
        </Form.Item>

        <Form.Item label={t('pages.clients.comment')}>
          <Radio.Group
            value={filters.hasComment}
            onChange={(e) => patch('hasComment', e.target.value)}
            optionType="button"
            buttonStyle="solid"
            options={[
              { value: '', label: t('all') },
              { value: 'yes', label: t('pages.clients.has') },
              { value: 'no', label: t('pages.clients.hasNot') },
            ]}
          />
        </Form.Item>
      </Form>
    </Drawer>
  );
}

function bucketLabel(key: string, t: (k: string) => string): string {
  switch (key) {
    case 'active':
      return t('subscription.active');
    case 'expiring':
      return t('depletingSoon');
    case 'depleted':
      return t('depleted');
    case 'deactive':
      return t('disabled');
    case 'online':
      return t('online');
    default:
      return key;
  }
}

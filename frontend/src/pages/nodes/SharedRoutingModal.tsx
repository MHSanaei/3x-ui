import { useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Alert, Button, Modal, Space, Spin, Switch, Table, Tag, Tooltip, Typography } from 'antd';
import type { TableColumnsType } from 'antd';
import {
  ArrowDownOutlined,
  ArrowUpOutlined,
  DeleteOutlined,
  EditOutlined,
  PlusOutlined,
} from '@ant-design/icons';

import { keys } from '@/api/queryKeys';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import { SharedRoutingSchema } from '@/generated/zod';
import RuleFormModal from '@/pages/xray/routing/RuleFormModal';
import type { RoutingRule } from '@/pages/xray/routing/RuleFormModal';
import { ruleCriteriaChips, toRuleRow } from '@/pages/xray/routing/helpers';
import { HttpUtil } from '@/utils';
import { routingRefusalText, routingSyncState } from './sharedRouting';
import type { RoutingSyncState } from './sharedRouting';

// Every stock template has these two; other tags are typed and checked by each node.
const COMMON_OUTBOUND_TAGS = ['direct', 'blocked'];

const STATE_COLORS: Record<Exclude<RoutingSyncState, 'none'>, string> = {
  synced: 'green',
  pending: 'gold',
  removing: 'gold',
  failed: 'red',
};

interface SharedRoutingModalProps {
  nodes: NodeRecord[];
  onClose: () => void;
}

interface RuleEntry {
  index: number;
  rule: RoutingRule;
}

interface SharedRoutingData {
  rules: RoutingRule[];
  hash: string;
  nodeIds: number[];
}

async function fetchSharedRouting(): Promise<SharedRoutingData> {
  const msg = await HttpUtil.get('/panel/api/nodes/routing', undefined, { silent: true });
  if (!msg.success || msg.obj == null) throw new Error(msg.msg || 'Failed to load shared routing');
  const parsed = SharedRoutingSchema.parse(msg.obj);
  return {
    rules: Array.isArray(parsed.rules) ? (parsed.rules as RoutingRule[]) : [],
    hash: parsed.hash,
    nodeIds: parsed.nodeIds,
  };
}

// Mounted only while open, so every opening starts from what the panel has stored.
export default function SharedRoutingModal({ nodes, onClose }: SharedRoutingModalProps) {
  const { t } = useTranslation();
  const { data, error } = useQuery({
    queryKey: keys.nodes.routing(),
    queryFn: fetchSharedRouting,
    gcTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
  if (data) return <SharedRoutingEditor saved={data} nodes={nodes} onClose={onClose} />;
  return (
    <Modal open title={t('pages.nodes.routing.title')} footer={null} onCancel={onClose}>
      {error ? <Alert type="error" showIcon title={error.message} /> : <Spin />}
    </Modal>
  );
}

interface SharedRoutingEditorProps extends SharedRoutingModalProps {
  saved: SharedRoutingData;
}

function SharedRoutingEditor({ saved, nodes, onClose }: SharedRoutingEditorProps) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const [rules, setRules] = useState<RoutingRule[]>(saved.rules);
  const [nodeIds, setNodeIds] = useState<number[]>(saved.nodeIds);
  const [saving, setSaving] = useState(false);
  const [editing, setEditing] = useState<{ index: number | null } | null>(null);

  const directNodes = useMemo(
    () => nodes.filter((node) => !node.transitive && typeof node.id === 'number'),
    [nodes],
  );

  function moveRule(index: number, offset: number) {
    setRules((current) => {
      const target = index + offset;
      if (target < 0 || target >= current.length) return current;
      const next = [...current];
      [next[index], next[target]] = [next[target], next[index]];
      return next;
    });
  }

  function confirmRule(rule: Record<string, unknown>) {
    const index = editing?.index ?? null;
    setRules((current) =>
      index == null ? [...current, rule] : current.map((old, i) => (i === index ? rule : old)),
    );
    setEditing(null);
  }

  async function save() {
    setSaving(true);
    try {
      const msg = await HttpUtil.post(
        '/panel/api/nodes/routing',
        { rules, nodeIds },
        { headers: { 'Content-Type': 'application/json' } },
      );
      if (msg.success) {
        await queryClient.invalidateQueries({ queryKey: keys.nodes.root() });
        onClose();
      }
    } finally {
      setSaving(false);
    }
  }

  const ruleRows = useMemo(() => rules.map((rule, index) => ({ index, rule })), [rules]);
  const ruleColumns: TableColumnsType<RuleEntry> = [
    {
      key: 'enabled',
      width: 56,
      render: (_value, { rule, index }) => (
        <Switch
          size="small"
          checked={rule.enabled !== false}
          aria-label={t('enable')}
          onChange={(enabled) =>
            setRules((current) =>
              current.map((old, i) => (i === index ? { ...old, enabled } : old)),
            )
          }
        />
      ),
    },
    {
      key: 'match',
      title: t('pages.xray.Routings'),
      render: (_value, { rule, index }) => (
        <Space size={4} wrap>
          {rule.comment && <Typography.Text strong>{rule.comment}</Typography.Text>}
          {ruleCriteriaChips(toRuleRow(rule, index)).map((chip) => (
            <Tag key={chip.label}>
              {chip.label}: <span dir="ltr">{chip.value}</span>
            </Tag>
          ))}
        </Space>
      ),
    },
    {
      key: 'target',
      title: t('pages.xray.ruleForm.outboundTag'),
      width: 140,
      render: (_value, { rule }) => (
        <Tag color="blue">
          <span dir="ltr">{rule.outboundTag || rule.balancerTag}</span>
        </Tag>
      ),
    },
    {
      key: 'actions',
      width: 150,
      render: (_value, { index }) => (
        <Space size={0}>
          <Button
            type="text"
            size="small"
            aria-label={t('edit')}
            icon={<EditOutlined aria-hidden />}
            onClick={() => setEditing({ index })}
          />
          <Button
            type="text"
            size="small"
            aria-label={t('pages.inbounds.form.moveUp')}
            icon={<ArrowUpOutlined aria-hidden />}
            disabled={index === 0}
            onClick={() => moveRule(index, -1)}
          />
          <Button
            type="text"
            size="small"
            aria-label={t('pages.inbounds.form.moveDown')}
            icon={<ArrowDownOutlined aria-hidden />}
            disabled={index === rules.length - 1}
            onClick={() => moveRule(index, 1)}
          />
          <Button
            type="text"
            size="small"
            danger
            aria-label={t('delete')}
            icon={<DeleteOutlined aria-hidden />}
            onClick={() => setRules((current) => current.filter((_old, i) => i !== index))}
          />
        </Space>
      ),
    },
  ];

  const nodeColumns: TableColumnsType<NodeRecord> = [
    { key: 'name', title: t('pages.nodes.name'), dataIndex: 'name' },
    {
      key: 'state',
      title: t('status'),
      render: (_value, node) => {
        const state = routingSyncState(node, saved.hash);
        if (state === 'none') return null;
        const reason = routingRefusalText(node.routingError ?? '', t);
        return (
          <Space size={4} wrap>
            <Tag color={STATE_COLORS[state]}>{t(`pages.nodes.routing.state.${state}`)}</Tag>
            {state === 'failed' && (
              <Typography.Text type="danger" dir="auto">
                {reason}
              </Typography.Text>
            )}
            {state === 'pending' && node.status !== 'online' && (
              <Typography.Text type="secondary">{t('offline')}</Typography.Text>
            )}
          </Space>
        );
      },
    },
  ];

  return (
    <Modal
      open
      title={t('pages.nodes.routing.title')}
      width={860}
      mask={{ closable: false }}
      onCancel={onClose}
      footer={
        <Space>
          <Button onClick={onClose}>{t('close')}</Button>
          <Button type="primary" loading={saving} onClick={save}>
            {t('save')}
          </Button>
        </Space>
      }
    >
      <Space orientation="vertical" size="middle" style={{ width: '100%' }}>
        <Alert type="info" showIcon title={t('pages.nodes.routing.intro')} />

        <Table<RuleEntry>
          size="small"
          pagination={false}
          rowKey="index"
          columns={ruleColumns}
          dataSource={ruleRows}
          locale={{ emptyText: t('pages.nodes.routing.noRules') }}
          scroll={{ x: 560 }}
        />
        <Tooltip title={rules.length >= 200 ? t('pages.nodes.routing.tooMany') : undefined}>
          <Button
            icon={<PlusOutlined aria-hidden />}
            disabled={rules.length >= 200}
            onClick={() => setEditing({ index: null })}
          >
            {t('pages.xray.Routings')}
          </Button>
        </Tooltip>

        <Table<NodeRecord>
          size="small"
          pagination={false}
          rowKey="id"
          columns={nodeColumns}
          dataSource={directNodes}
          rowSelection={{
            selectedRowKeys: nodeIds,
            onChange: (selected) => setNodeIds(selected.map(Number)),
          }}
          title={() => t('pages.nodes.routing.nodes')}
        />
      </Space>

      <RuleFormModal
        open={editing != null}
        rule={editing?.index != null ? (rules[editing.index] ?? null) : null}
        inboundTags={[]}
        outboundTags={COMMON_OUTBOUND_TAGS}
        balancerTags={[]}
        takenRuleTags={rules.flatMap((rule, i) =>
          rule.ruleTag && i !== editing?.index ? [rule.ruleTag] : [],
        )}
        shared
        onClose={() => setEditing(null)}
        onConfirm={confirmRule}
      />
    </Modal>
  );
}

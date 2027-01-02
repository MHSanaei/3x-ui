import { useEffect, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  AutoComplete,
  Button,
  Card,
  Input,
  InputNumber,
  Popconfirm,
  Select,
  Space,
  Tag,
  Typography,
} from 'antd';
import {
  ArrowDownOutlined,
  ArrowUpOutlined,
  DeleteOutlined,
  DownOutlined,
  PlusOutlined,
  RightOutlined,
  StarFilled,
  StarOutlined,
} from '@ant-design/icons';
import type { AllSetting } from '@/models/setting';
import { HttpUtil } from '@/utils';
import { onNumber } from '@/utils/onNumber';
import {
  RIFT_LIMITS,
  isValidGoRE2Regex,
  isValidGroupId,
  isValidRuleMatch,
  nextUniqueId,
  parseRiftConfigJson,
  serializeRiftConfig,
  type RiftGroupedGroup,
  type RiftGroupedRule,
  type RiftRoutingConfig,
} from './riftTypes';

const EMPTY_GROUPS: RiftGroupedGroup[] = [];
const EMPTY_RULES: RiftGroupedRule[] = [];

interface GroupIdInputProps {
  value: string;
  otherIds: string[];
  ariaLabel: string;
  placeholder: string;
  invalidTitle: string;
  disabled?: boolean;
  style?: React.CSSProperties;
  onCommit: (nextId: string) => void;
}

function GroupIdInput({
  value,
  otherIds,
  ariaLabel,
  placeholder,
  invalidTitle,
  disabled,
  style,
  onCommit,
}: GroupIdInputProps) {
  const [draft, setDraft] = useState(value);
  const [editing, setEditing] = useState(false);

  const displayValue = editing ? draft : value;
  const trimmed = displayValue.trim();
  const isInvalid = editing && trimmed !== value && !isValidGroupId(trimmed, otherIds);

  const commit = () => {
    setEditing(false);
    const next = draft.trim();
    if (next === value || !isValidGroupId(next, otherIds)) {
      setDraft(value);
      return;
    }
    onCommit(next);
  };

  return (
    <Input
      aria-label={ariaLabel}
      disabled={disabled}
      value={displayValue}
      placeholder={placeholder}
      status={isInvalid ? 'error' : undefined}
      title={isInvalid ? invalidTitle : undefined}
      style={style}
      onFocus={() => {
        setDraft(value);
        setEditing(true);
      }}
      onChange={(e) => setDraft(e.target.value)}
      onBlur={commit}
      onPressEnter={(e) => e.currentTarget.blur()}
      onKeyDown={(e) => {
        if (e.key === 'Escape') {
          setEditing(false);
          setDraft(value);
          e.currentTarget.blur();
        }
      }}
    />
  );
}

interface NodePositionInputProps {
  position: number;
  total: number;
  ariaLabel: string;
  disabled?: boolean;
  onMoveTo: (newOneBasedPos: number) => void;
}

function NodePositionInput({
  position,
  total,
  ariaLabel,
  disabled,
  onMoveTo,
}: NodePositionInputProps) {
  const [draft, setDraft] = useState<string>(String(position));
  const [editing, setEditing] = useState(false);

  const commit = () => {
    setEditing(false);
    const parsed = Number.parseInt(draft.trim(), 10);
    if (!Number.isFinite(parsed) || parsed === position) {
      setDraft(String(position));
      return;
    }
    const clamped = Math.max(1, Math.min(total, parsed));
    setDraft(String(clamped));
    if (clamped !== position) {
      onMoveTo(clamped);
    }
  };

  return (
    <input
      type="number"
      aria-label={ariaLabel}
      disabled={disabled}
      min={1}
      max={total}
      value={editing ? draft : String(position)}
      style={{
        width: 44,
        height: 24,
        padding: '0 4px',
        textAlign: 'center',
        fontSize: 12,
        fontFamily: 'monospace',
        borderRadius: 5,
        border: '1px solid rgba(128,128,128,0.35)',
        background: 'transparent',
        color: 'inherit',
        flexShrink: 0,
      }}
      onFocus={(e) => {
        setDraft(String(position));
        setEditing(true);
        e.currentTarget.select();
      }}
      onChange={(e) => setDraft(e.target.value)}
      onBlur={commit}
      onKeyDown={(e) => {
        if (e.key === 'Enter') {
          e.currentTarget.blur();
        } else if (e.key === 'Escape') {
          setEditing(false);
          setDraft(String(position));
          e.currentTarget.blur();
        }
      }}
    />
  );
}

interface RiftGroupsSubTabProps {
  allSetting: AllSetting;
  updateSetting: (patch: Partial<AllSetting>) => void;
  isMobile: boolean;
}

export default function RiftGroupsSubTab({
  allSetting,
  updateSetting,
  isMobile,
}: RiftGroupsSubTabProps) {
  const { t } = useTranslation();
  const [expandedGroups, setExpandedGroups] = useState<Record<string, boolean>>({});
  const [nodeDrafts, setNodeDrafts] = useState<Record<string, string>>({});
  const [ruleSearch, setRuleSearch] = useState('');
  const [panelNodes, setPanelNodes] = useState<string[]>([]);
  const [panelNodesLoaded, setPanelNodesLoaded] = useState(false);

  useEffect(() => {
    let cancelled = false;
    (async () => {
      try {
        const res = await HttpUtil.get<string[]>(
          '/panel/api/setting/rift/nodeSuggestions',
          undefined,
          { silent: true },
        );
        if (!cancelled && res?.success && Array.isArray(res.obj)) {
          setPanelNodes(res.obj);
          setPanelNodesLoaded(true);
        }
      } catch {
        // Optional suggestions
      }
    })();
    return () => {
      cancelled = true;
    };
  }, []);

  const { config, error: parseError } = useMemo(
    () => parseRiftConfigJson(allSetting.subRiftConfigJson),
    [allSetting.subRiftConfigJson],
  );
  const locked = !!parseError;

  const routing: RiftRoutingConfig = config.routing ?? {};
  const grouped = routing.grouped ?? {};
  const groups = grouped.groups ?? EMPTY_GROUPS;
  const groupedRules = grouped.rules ?? EMPTY_RULES;

  const groupCardKeys = useMemo(() => {
    const seen = new Map<string, number>();
    return groups.map((g) => {
      const rawKey = g.id || '__empty__';
      const occ = seen.get(rawKey) ?? 0;
      seen.set(rawKey, occ + 1);
      return occ === 0 ? rawKey : `${rawKey}#${occ}`;
    });
  }, [groups]);

  const commitGrouped = (nextGroups: RiftGroupedGroup[], nextRules: RiftGroupedRule[]) => {
    if (locked) return;
    updateSetting({
      subRiftConfigJson: serializeRiftConfig({
        ...config,
        routing: {
          ...routing,
          grouped: { groups: nextGroups, rules: nextRules },
        },
      }),
    });
  };

  const addGroup = () => {
    if (locked || groups.length >= RIFT_LIMITS.maxGroups) return;
    const newId = nextUniqueId(
      'group_',
      groups.map((g) => g.id),
      groups.length + 1,
    );
    const numSuffix = newId.replace('group_', '');
    commitGrouped(
      [
        ...groups,
        {
          id: newId,
          name: `${t('pages.settings.subRiftGroupPrefix')} ${numSuffix}`,
          type: 'select',
          nodes: [],
          default: 'auto',
        },
      ],
      groupedRules,
    );
    setExpandedGroups((prev) => ({ ...prev, [newId]: true }));
  };

  const updateGroup = (index: number, patch: Partial<RiftGroupedGroup>) => {
    const oldGroup = groups[index];
    const oldId = oldGroup?.id;
    const oldName = oldGroup?.name;
    const oldKey = groupCardKeys[index];
    const nextGroups = groups.map((g, i) => (i === index ? { ...g, ...patch } : g));
    let nextRules = groupedRules;
    if (patch.id !== undefined && oldId && patch.id !== oldId) {
      const nextId = patch.id;
      nextRules = nextRules.map((r) => (r.target === oldId ? { ...r, target: nextId } : r));
      if (oldKey) {
        setExpandedGroups((prev) => {
          if (!(oldKey in prev)) return prev;
          const next = { ...prev };
          next[nextId] = prev[oldKey];
          delete next[oldKey];
          return next;
        });
        setNodeDrafts((prev) => {
          if (!(oldKey in prev)) return prev;
          const next = { ...prev };
          next[nextId] = prev[oldKey];
          delete next[oldKey];
          return next;
        });
      }
    }
    if (patch.name !== undefined && oldName && patch.name !== oldName) {
      const nextName = patch.name;
      nextRules = nextRules.map((r) => (r.target === oldName ? { ...r, target: nextName } : r));
    }
    commitGrouped(nextGroups, nextRules);
  };

  const removeGroup = (index: number) => {
    const removed = groups[index];
    const removedKey = groupCardKeys[index];
    const nextGroups = groups.filter((_, i) => i !== index);
    const nextRules = removed
      ? groupedRules.map((r) =>
          r.target === removed.id || r.target === removed.name ? { ...r, target: 'PROXY' } : r,
        )
      : groupedRules;
    if (removedKey) {
      setExpandedGroups((prev) => {
        if (!(removedKey in prev)) return prev;
        const next = { ...prev };
        delete next[removedKey];
        return next;
      });
      setNodeDrafts((prev) => {
        if (!(removedKey in prev)) return prev;
        const next = { ...prev };
        delete next[removedKey];
        return next;
      });
    }
    commitGrouped(nextGroups, nextRules);
  };

  const addNodeToGroup = (groupIdx: number, rawName?: string) => {
    const g = groups[groupIdx];
    const key = groupCardKeys[groupIdx];
    const val = (rawName ?? nodeDrafts[key] ?? '').trim();
    if (!val) return;
    const current = g.nodes ?? [];
    if (current.includes(val)) {
      setNodeDrafts((prev) => ({ ...prev, [key]: '' }));
      return;
    }
    const nextNodes = [...current, val];
    updateGroup(groupIdx, {
      nodes: nextNodes,
      default: g.default && g.default !== 'auto' ? g.default : nextNodes[0],
    });
    setNodeDrafts((prev) => ({ ...prev, [key]: '' }));
  };

  const moveNodeToPosition = (groupIdx: number, fromIdx: number, toOneBased: number) => {
    const g = groups[groupIdx];
    const current = [...(g.nodes ?? [])];
    const toIdx = Math.max(0, Math.min(current.length - 1, toOneBased - 1));
    if (fromIdx === toIdx) return;
    const [item] = current.splice(fromIdx, 1);
    current.splice(toIdx, 0, item);
    updateGroup(groupIdx, { nodes: current });
  };

  const removeNodeFromGroup = (groupIdx: number, nodeIdx: number) => {
    const g = groups[groupIdx];
    const current = g.nodes ?? [];
    const removed = current[nodeIdx];
    const nextNodes = current.filter((_, i) => i !== nodeIdx);
    const nextDefault = g.default === removed ? nextNodes[0] || 'auto' : g.default;
    updateGroup(groupIdx, { nodes: nextNodes, default: nextDefault });
  };

  const liveNodeSet = useMemo(() => {
    const s = new Set<string>(['DIRECT', 'BLOCK', 'REJECT', 'PROXY', 'auto']);
    for (const n of panelNodes) s.add(n);
    for (const g of groups) {
      if (g.id) s.add(g.id);
      if (g.name) s.add(g.name);
    }
    return s;
  }, [panelNodes, groups]);

  const removeStaleNodesFromGroup = (groupIdx: number) => {
    const g = groups[groupIdx];
    const current = g.nodes ?? [];
    const nextNodes = current.filter((n) => liveNodeSet.has(n));
    const nextDefault =
      g.default && nextNodes.includes(g.default) ? g.default : nextNodes[0] || 'auto';
    updateGroup(groupIdx, { nodes: nextNodes, default: nextDefault });
  };

  const addGroupedRule = () => {
    if (locked || groupedRules.length >= RIFT_LIMITS.maxRules) return;
    commitGrouped(groups, [...groupedRules, { match: '', target: groups[0]?.id || 'PROXY' }]);
  };

  const updateGroupedRule = (index: number, patch: Partial<RiftGroupedRule>) => {
    commitGrouped(
      groups,
      groupedRules.map((r, i) => (i === index ? { ...r, ...patch } : r)),
    );
  };

  const removeGroupedRule = (index: number) => {
    commitGrouped(
      groups,
      groupedRules.filter((_, i) => i !== index),
    );
  };

  const allSuggestions = useMemo(() => {
    const set = new Set<string>();
    groups.forEach((g) => {
      if (g.name) set.add(g.name);
    });
    panelNodes.forEach((n) => set.add(n));
    groups.forEach((g) => (g.nodes ?? []).forEach((n) => set.add(n)));
    return Array.from(set);
  }, [groups, panelNodes]);

  const filteredRules = useMemo(() => {
    const q = ruleSearch.trim().toLowerCase();
    return groupedRules
      .map((rule, idx) => ({ rule, idx }))
      .filter(
        ({ rule }) =>
          !q || rule.match.toLowerCase().includes(q) || rule.target.toLowerCase().includes(q),
      );
  }, [groupedRules, ruleSearch]);

  return (
    <Space direction="vertical" style={{ width: '100%' }} size="middle">
      <Card
        size="small"
        title={
          <Space wrap>
            <span>{t('pages.settings.subRiftGroupsTitle')}</span>
            <Tag color={groups.length >= RIFT_LIMITS.maxGroups ? 'red' : 'blue'}>
              {groups.length} / {RIFT_LIMITS.maxGroups}
            </Tag>
          </Space>
        }
        extra={
          <Button
            size="small"
            icon={<PlusOutlined aria-hidden />}
            disabled={locked || groups.length >= RIFT_LIMITS.maxGroups}
            onClick={addGroup}
          >
            {t('pages.settings.subRiftAddGroup')}
          </Button>
        }
      >
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 10 }}
          message={t('pages.settings.subRiftRemarkTemplateHint')}
        />
        {groups.length === 0 ? (
          <Typography.Text type="secondary">{t('pages.settings.subRiftNoGroups')}</Typography.Text>
        ) : (
          <Space direction="vertical" style={{ width: '100%' }} size="small">
            {groups.map((g, idx) => {
              const cardKey = groupCardKeys[idx];
              const isExpanded = !!expandedGroups[cardKey];
              const gNodes = g.nodes ?? [];
              const otherIds = groups.filter((_, i) => i !== idx).map((o) => o.id);
              const candidatePool =
                g.type === 'select' ? ['DIRECT', ...allSuggestions] : allSuggestions;
              const options = Array.from(new Set(candidatePool))
                .filter((s) => s !== g.name && !gNodes.includes(s))
                .map((value) => ({ value }));
              const nameInvalid = !g.name.trim() || Array.from(g.name).length > 120;
              const filterInvalid =
                !!g.filter &&
                (Array.from(g.filter).length > 128 || !isValidGoRE2Regex(g.filter, 128));

              return (
                <Card key={cardKey} size="small" type="inner">
                  <div
                    style={{
                      display: 'flex',
                      flexWrap: 'wrap',
                      gap: 8,
                      alignItems: 'center',
                    }}
                  >
                    <Button
                      size="small"
                      type={isExpanded ? 'primary' : 'default'}
                      ghost={isExpanded}
                      icon={
                        isExpanded ? <DownOutlined aria-hidden /> : <RightOutlined aria-hidden />
                      }
                      onClick={() =>
                        setExpandedGroups((prev) => ({ ...prev, [cardKey]: !prev[cardKey] }))
                      }
                    >
                      {t('pages.settings.subRiftGroupNodesBtn')} ({gNodes.length})
                    </Button>
                    <GroupIdInput
                      ariaLabel={t('pages.settings.subRiftGroupIdLabel')}
                      placeholder={t('pages.settings.subRiftGroupIdPlaceholder')}
                      invalidTitle={t('pages.settings.subRiftGroupIdInvalid')}
                      disabled={locked}
                      value={g.id}
                      otherIds={otherIds}
                      style={{ flex: isMobile ? '1 1 110px' : '0 0 110px' }}
                      onCommit={(nextId) => updateGroup(idx, { id: nextId })}
                    />
                    <Input
                      aria-label={t('pages.settings.subRiftGroupNameLabel')}
                      disabled={locked}
                      value={g.name}
                      maxLength={120}
                      status={nameInvalid ? 'error' : undefined}
                      placeholder={t('pages.settings.subRiftGroupNamePlaceholder')}
                      style={{ flex: isMobile ? '1 1 140px' : '0 0 165px' }}
                      onChange={(e) => updateGroup(idx, { name: e.target.value })}
                    />
                    <Select
                      aria-label={t('pages.settings.subRiftGroupTypeLabel')}
                      disabled={locked}
                      value={g.type}
                      style={{ flex: isMobile ? '1 1 110px' : '0 0 115px' }}
                      popupMatchSelectWidth={false}
                      onChange={(v) => updateGroup(idx, { type: v })}
                      options={[
                        { value: 'select', label: 'select' },
                        { value: 'url-test', label: 'url-test' },
                        { value: 'fallback', label: 'fallback' },
                      ]}
                    />
                    <Input
                      aria-label={t('pages.settings.subRiftGroupFilterLabel')}
                      disabled={locked}
                      value={g.filter || ''}
                      maxLength={128}
                      status={filterInvalid ? 'error' : undefined}
                      placeholder={t('pages.settings.subRiftGroupFilterPlaceholder')}
                      style={{ flex: isMobile ? '1 1 150px' : '1 1 140px', maxWidth: 220 }}
                      onChange={(e) => updateGroup(idx, { filter: e.target.value })}
                    />
                    <InputNumber
                      aria-label={t('pages.settings.subRiftGroupIntervalLabel')}
                      disabled={locked}
                      value={g.interval_sec || 0}
                      min={0}
                      max={3600}
                      placeholder={t('pages.settings.subRiftGroupIntervalPlaceholder')}
                      style={{ width: 80 }}
                      onChange={onNumber((v) => updateGroup(idx, { interval_sec: v || undefined }))}
                    />
                    <Popconfirm
                      title={t('delete')}
                      description={t('pages.settings.subRiftRemoveGroupConfirm')}
                      okButtonProps={{ danger: true }}
                      disabled={locked}
                      onConfirm={() => removeGroup(idx)}
                    >
                      <Button
                        danger
                        size="small"
                        disabled={locked}
                        aria-label={t('delete')}
                        icon={<DeleteOutlined aria-hidden />}
                      />
                    </Popconfirm>
                  </div>

                  {isExpanded && (
                    <div
                      style={{
                        marginTop: 10,
                        paddingTop: 10,
                        borderTop: '1px solid rgba(128,128,128,0.18)',
                      }}
                    >
                      <div
                        style={{
                          display: 'flex',
                          flexWrap: 'wrap',
                          gap: 8,
                          marginBottom: 8,
                          alignItems: 'center',
                        }}
                      >
                        <AutoComplete
                          aria-label={t('pages.settings.subRiftAddNodeToGroup')}
                          disabled={locked}
                          value={nodeDrafts[cardKey] || ''}
                          options={options}
                          style={{ flex: '1 1 220px', minWidth: 0 }}
                          placeholder={t('pages.settings.subRiftAddNodePlaceholder')}
                          filterOption={(inputValue, option) =>
                            (option?.value || '').toLowerCase().includes(inputValue.toLowerCase())
                          }
                          onChange={(v) => setNodeDrafts((prev) => ({ ...prev, [cardKey]: v }))}
                          onSelect={(v) => addNodeToGroup(idx, v)}
                        />
                        <Button
                          size="small"
                          type="primary"
                          disabled={locked}
                          icon={<PlusOutlined aria-hidden />}
                          onClick={() => addNodeToGroup(idx)}
                        >
                          {t('pages.settings.subRiftAddNodeBtn')}
                        </Button>
                        {panelNodes.length > 0 && (
                          <Button
                            size="small"
                            disabled={locked}
                            onClick={() => {
                              const merged = Array.from(new Set([...gNodes, ...panelNodes]));
                              updateGroup(idx, {
                                nodes: merged,
                                default: g.default && g.default !== 'auto' ? g.default : merged[0],
                              });
                            }}
                          >
                            {t('pages.settings.subRiftAddAllPanelNodes')}
                          </Button>
                        )}
                        {panelNodesLoaded && gNodes.some((n) => !liveNodeSet.has(n)) && (
                          <Popconfirm
                            title={t('pages.settings.subRiftRemoveStaleNodes')}
                            description={t('pages.settings.subRiftRemoveStaleNodesConfirm')}
                            okButtonProps={{ danger: true }}
                            disabled={locked}
                            onConfirm={() => removeStaleNodesFromGroup(idx)}
                          >
                            <Button size="small" danger disabled={locked}>
                              {t('pages.settings.subRiftRemoveStaleNodes')}
                            </Button>
                          </Popconfirm>
                        )}
                      </div>

                      {gNodes.length === 0 ? (
                        <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                          {t('pages.settings.subRiftGroupNodesEmpty')}
                        </Typography.Text>
                      ) : (
                        <div
                          style={{
                            maxHeight: 280,
                            overflowY: 'auto',
                            display: 'flex',
                            flexDirection: 'column',
                            gap: 4,
                          }}
                        >
                          {gNodes.map((nodeName, nIdx) => {
                            const isDefault = g.default === nodeName;
                            const isMissing = panelNodesLoaded && !liveNodeSet.has(nodeName);
                            return (
                              <div
                                key={`${nodeName}-${nIdx}`}
                                style={{
                                  display: 'flex',
                                  alignItems: 'center',
                                  justifyContent: 'space-between',
                                  gap: 8,
                                  padding: '4px 8px',
                                  borderRadius: 6,
                                  background: isMissing
                                    ? 'rgba(245, 158, 11, 0.14)'
                                    : isDefault
                                      ? 'rgba(56, 189, 248, 0.12)'
                                      : 'rgba(128, 128, 128, 0.08)',
                                }}
                              >
                                <div
                                  style={{
                                    display: 'flex',
                                    alignItems: 'center',
                                    gap: 8,
                                    minWidth: 0,
                                    flex: 1,
                                  }}
                                >
                                  <NodePositionInput
                                    position={nIdx + 1}
                                    total={gNodes.length}
                                    disabled={locked}
                                    ariaLabel={t('pages.settings.subRiftNodePositionAria', {
                                      position: nIdx + 1,
                                    })}
                                    onMoveTo={(pos) => moveNodeToPosition(idx, nIdx, pos)}
                                  />
                                  <Typography.Text ellipsis style={{ fontSize: 12 }}>
                                    {nodeName}
                                  </Typography.Text>
                                  {isDefault && (
                                    <Tag color="blue">
                                      {t('pages.settings.subRiftGroupDefaultTag')}
                                    </Tag>
                                  )}
                                  {isMissing && (
                                    <Tag color="warning">
                                      {t('pages.settings.subRiftNodeMissingInPanel')}
                                    </Tag>
                                  )}
                                </div>
                                <Space size={2} style={{ flexShrink: 0 }}>
                                  <Button
                                    size="small"
                                    type="text"
                                    disabled={locked}
                                    aria-label={t('pages.settings.subRiftGroupSetDefault')}
                                    icon={
                                      isDefault ? (
                                        <StarFilled aria-hidden style={{ color: '#f59e0b' }} />
                                      ) : (
                                        <StarOutlined aria-hidden />
                                      )
                                    }
                                    onClick={() => updateGroup(idx, { default: nodeName })}
                                  />
                                  <Button
                                    size="small"
                                    type="text"
                                    aria-label={t('pages.settings.subRiftGroupMoveUp')}
                                    disabled={locked || nIdx === 0}
                                    icon={<ArrowUpOutlined aria-hidden />}
                                    onClick={() => moveNodeToPosition(idx, nIdx, nIdx)}
                                  />
                                  <Button
                                    size="small"
                                    type="text"
                                    aria-label={t('pages.settings.subRiftGroupMoveDown')}
                                    disabled={locked || nIdx === gNodes.length - 1}
                                    icon={<ArrowDownOutlined aria-hidden />}
                                    onClick={() => moveNodeToPosition(idx, nIdx, nIdx + 2)}
                                  />
                                  <Button
                                    size="small"
                                    type="text"
                                    danger
                                    disabled={locked}
                                    aria-label={t('delete')}
                                    icon={<DeleteOutlined aria-hidden />}
                                    onClick={() => removeNodeFromGroup(idx, nIdx)}
                                  />
                                </Space>
                              </div>
                            );
                          })}
                        </div>
                      )}
                    </div>
                  )}
                </Card>
              );
            })}
          </Space>
        )}
      </Card>

      <Card
        size="small"
        title={
          <Space wrap>
            <span>{t('pages.settings.subRiftRulesTitle')}</span>
            <Tag color="geekblue">
              {t('pages.settings.subRiftRulesCountTag', {
                shown: filteredRules.length,
                total: groupedRules.length,
                max: RIFT_LIMITS.maxRules,
              })}
            </Tag>
          </Space>
        }
        extra={
          <Space wrap>
            <Input
              aria-label={t('pages.settings.subRiftFilterRulesPlaceholder')}
              allowClear
              size="small"
              style={{ width: isMobile ? 140 : 210 }}
              placeholder={t('pages.settings.subRiftFilterRulesPlaceholder')}
              value={ruleSearch}
              onChange={(e) => setRuleSearch(e.target.value)}
            />
            <Button
              size="small"
              icon={<PlusOutlined aria-hidden />}
              disabled={locked || groupedRules.length >= RIFT_LIMITS.maxRules}
              onClick={addGroupedRule}
            >
              {t('pages.settings.subRiftAddRule')}
            </Button>
          </Space>
        }
      >
        {groupedRules.length === 0 ? (
          <Typography.Text type="secondary">{t('pages.settings.subRiftNoRules')}</Typography.Text>
        ) : (
          <div style={{ maxHeight: 420, overflowY: 'auto', paddingRight: 4 }}>
            <Space direction="vertical" style={{ width: '100%' }} size="small">
              {filteredRules.map(({ rule: r, idx }) => (
                <div
                  key={idx}
                  style={{ display: 'flex', flexWrap: 'wrap', gap: 8, alignItems: 'center' }}
                >
                  <Input
                    aria-label={t('pages.settings.subRiftRuleMatchLabel')}
                    disabled={locked}
                    value={r.match}
                    maxLength={512}
                    status={!isValidRuleMatch(r.match) ? 'error' : undefined}
                    placeholder="geosite:openai / domain:claude.ai"
                    style={{ flex: '1 1 200px', minWidth: 0 }}
                    onChange={(e) => updateGroupedRule(idx, { match: e.target.value })}
                  />
                  <Select
                    aria-label={t('pages.settings.subRiftRuleTargetLabel')}
                    disabled={locked}
                    value={r.target}
                    style={{ flex: isMobile ? '1 1 150px' : '0 0 185px' }}
                    popupMatchSelectWidth={false}
                    onChange={(v) => updateGroupedRule(idx, { target: v })}
                    options={[
                      { value: 'DIRECT', label: 'DIRECT' },
                      { value: 'PROXY', label: 'PROXY' },
                      { value: 'BLOCK', label: 'BLOCK' },
                      { value: 'REJECT', label: 'REJECT' },
                      ...groups.map((g) => ({
                        value: g.id,
                        label: `${t('pages.settings.subRiftGroupPrefix')}: ${g.name || g.id}`,
                      })),
                    ]}
                  />
                  <Button
                    danger
                    size="small"
                    disabled={locked}
                    aria-label={t('delete')}
                    icon={<DeleteOutlined aria-hidden />}
                    onClick={() => removeGroupedRule(idx)}
                  />
                </div>
              ))}
            </Space>
          </div>
        )}
      </Card>
    </Space>
  );
}

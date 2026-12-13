import { useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Alert, Button, Input, Modal, Space, Table, Tag, Typography, message } from 'antd';
import type { ColumnsType } from 'antd/es/table';

import {
  GROUP_CLIENT_PAGE_SIZE,
  MAX_GROUP_EXCLUSIONS,
  fetchGroupClients,
  useGroupClientPage,
  type GroupClientSelection,
} from '@/api/groupClients';
import type { GroupClientRow } from '@/generated/zod';

interface GroupClientsModalProps {
  group: string;
  mode: 'add' | 'remove';
  onClose: () => void;
  onSubmit: (selection: GroupClientSelection) => Promise<{ affected?: number } | null>;
}

export default function GroupClientsModal({
  group,
  mode,
  onClose,
  onSubmit,
}: GroupClientsModalProps) {
  const { t } = useTranslation();
  const [messages, holder] = message.useMessage();
  const [page, setPage] = useState(1);
  const [search, setSearch] = useState('');
  const [debouncedSearch, setDebouncedSearch] = useState('');
  const [choices, setChoices] = useState(new Set<number>());
  const [frozen, setFrozen] = useState<{
    token: string;
    count: number;
    maxId: number;
    search: string;
  }>();
  const [busy, setBusy] = useState<'freeze' | 'submit'>();
  const action = useRef(false);

  useEffect(() => {
    const timer = window.setTimeout(() => setDebouncedSearch(search), 220);
    return () => window.clearTimeout(timer);
  }, [search]);

  const query = useGroupClientPage(
    {
      group,
      mode,
      page,
      search: debouncedSearch,
      maxId: frozen?.maxId,
      scopeSearch: frozen?.search,
    },
    search === debouncedSearch,
  );
  const loading = search !== debouncedSearch || query.isFetching;
  const rows = loading ? [] : (query.data?.items ?? []);
  const selected = frozen ? frozen.count - choices.size : choices.size;
  const visible = rows.filter((row) => !frozen || row.inScope);
  const add = mode === 'add';

  function clearSelection() {
    setFrozen(undefined);
    setChoices(new Set());
  }

  function selectVisible(keys: React.Key[]) {
    const checked = new Set(keys);
    const next = new Set(choices);
    for (const row of visible) {
      if (frozen ? !checked.has(row.id) : checked.has(row.id)) next.add(row.id);
      else next.delete(row.id);
    }
    if (next.size > (frozen ? MAX_GROUP_EXCLUSIONS : 50_000)) {
      messages.warning(
        t('pages.groups.selectionLimit', { count: frozen ? MAX_GROUP_EXCLUSIONS : 50_000 }),
      );
      return;
    }
    setChoices(next);
  }

  async function selectAll() {
    if (action.current || loading) return;
    action.current = true;
    setBusy('freeze');
    try {
      const result = await fetchGroupClients({
        group,
        mode,
        search: debouncedSearch,
        freeze: true,
      });
      if (!result.scopeToken || !result.maxId || !result.total) {
        clearSelection();
        return;
      }
      setChoices(new Set());
      setFrozen({
        token: result.scopeToken,
        maxId: result.maxId,
        count: result.total,
        search: debouncedSearch,
      });
    } catch (error) {
      messages.error((error instanceof Error && error.message) || t('somethingWentWrong'));
    } finally {
      action.current = false;
      setBusy(undefined);
    }
  }

  async function submit() {
    if (action.current || selected <= 0) return;
    action.current = true;
    setBusy('submit');
    try {
      const selection: GroupClientSelection = frozen
        ? {
            mode: 'allMatching',
            scopeToken: frozen.token,
            search: frozen.search,
            excludedClientIds: [...choices],
          }
        : { mode: 'explicit', clientIds: [...choices] };
      const result = await onSubmit(selection);
      if (result) {
        messages.success(
          t(add ? 'pages.groups.addToGroupResult' : 'pages.groups.removeFromGroupResult', {
            count: result.affected ?? 0,
            name: group,
          }),
        );
        onClose();
      }
    } finally {
      action.current = false;
      setBusy(undefined);
    }
  }

  const columns: ColumnsType<GroupClientRow> = [
    { title: t('pages.inbounds.email'), dataIndex: 'email', width: 220, ellipsis: true },
    { title: t('comment'), dataIndex: 'comment', ellipsis: true },
    ...(add
      ? [
          {
            title: t('pages.clients.group'),
            dataIndex: 'group',
            width: 140,
            ellipsis: true,
            render: (label: string) => (label ? <Tag color="geekblue">{label}</Tag> : '—'),
          },
        ]
      : []),
    {
      title: t('enable'),
      dataIndex: 'enable',
      width: 100,
      render: (enabled: boolean) => (
        <Tag color={enabled ? 'success' : undefined}>
          {t(enabled ? 'enable' : 'pages.inbounds.attachClientsStatusDisabled')}
        </Tag>
      ),
    },
  ];

  return (
    <Modal
      open
      onCancel={() => {
        if (!action.current) onClose();
      }}
      onOk={submit}
      okButtonProps={{ disabled: selected <= 0 || !!busy, danger: !add }}
      confirmLoading={busy === 'submit'}
      okText={t(add ? 'add' : 'remove')}
      cancelText={t('cancel')}
      cancelButtonProps={{ disabled: !!busy }}
      title={t(add ? 'pages.groups.addToGroupTitle' : 'pages.groups.removeFromGroupTitle', {
        name: group,
      })}
      width={720}
    >
      {holder}
      <Typography.Paragraph type="secondary">
        {t(add ? 'pages.groups.addToGroupDesc' : 'pages.groups.removeFromGroupDesc')}
      </Typography.Paragraph>
      <Space orientation="vertical" size="small" style={{ width: '100%' }}>
        <Input.Search
          allowClear
          disabled={!!busy}
          value={search}
          onChange={(event) => {
            setSearch(event.target.value);
            setPage(1);
          }}
          maxLength={256}
          placeholder={t('pages.inbounds.attachClientsSearchPlaceholder')}
          aria-label={t('pages.inbounds.attachClientsSearchPlaceholder')}
          style={{ maxWidth: 320 }}
        />
        <Space wrap>
          <Button
            size="small"
            disabled={!!busy || loading || !visible.length}
            onClick={() => selectVisible(visible.map((row) => row.id))}
          >
            {t('pages.inbounds.attachSelectPage')}
          </Button>
          <Button
            size="small"
            disabled={!!busy || loading || !query.data?.total}
            loading={busy === 'freeze'}
            aria-pressed={!!frozen}
            onClick={selectAll}
          >
            {t('pages.groups.selectAllMatching')}
          </Button>
          <Button
            size="small"
            disabled={!!busy || (!choices.size && !frozen)}
            onClick={clearSelection}
          >
            {t('pages.inbounds.attachClearSelection')}
          </Button>
          {frozen && choices.size > 0 && (
            <Button size="small" disabled={!!busy} onClick={() => setChoices(new Set())}>
              {t('pages.inbounds.attachClearExclusions')}
            </Button>
          )}
          <Typography.Text role="status" type="secondary">
            {t('pages.inbounds.attachClientsSelectedCount', {
              selected,
              total: frozen?.count ?? query.data?.total ?? 0,
            })}
          </Typography.Text>
        </Space>
        {query.isError && (
          <Alert showIcon type="error" title={query.error.message || t('somethingWentWrong')} />
        )}
        {!loading && !query.isError && !search && query.data?.total === 0 && (
          <Alert
            type="info"
            showIcon
            title={t(add ? 'pages.groups.addToGroupEmpty' : 'pages.groups.removeFromGroupEmpty')}
          />
        )}
        <Table<GroupClientRow>
          size="small"
          rowKey="id"
          virtual
          columns={columns}
          dataSource={rows}
          loading={loading}
          scroll={{ x: 620, y: 320 }}
          pagination={{
            current: page,
            pageSize: GROUP_CLIENT_PAGE_SIZE,
            total: query.data?.total ?? 0,
            showSizeChanger: false,
            disabled: !!busy,
            onChange: setPage,
          }}
          rowSelection={{
            selectedRowKeys: visible
              .filter((row) => choices.has(row.id) !== !!frozen)
              .map((row) => row.id),
            onChange: selectVisible,
            getTitleCheckboxProps: () => ({ 'aria-label': t('pages.inbounds.attachSelectPage') }),
            getCheckboxProps: (row) => ({
              'aria-label': row.email,
              disabled: !!busy || (!!frozen && !row.inScope),
            }),
          }}
        />
      </Space>
    </Modal>
  );
}

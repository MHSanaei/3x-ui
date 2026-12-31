import { useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  Button,
  Input,
  Modal,
  Pagination,
  Progress,
  Space,
  Table,
  Tag,
  Typography,
} from 'antd';
import type { ColumnsType } from 'antd/es/table';

import type {
  DetachCandidate as ClientRow,
  DetachCandidatePage as CandidatePage,
  DetachJobStatus as JobStatus,
  DetachScopeSummary as FrozenSelection,
} from '@/generated/types';
import { HttpUtil, PromiseUtil, RandomUtil } from '@/utils';
import { getMessage } from '@/utils/messageBus';
import type { DBInbound } from '@/models/dbinbound';

const PAGE_SIZE = 100;
const CANDIDATES = '/panel/api/clients/detachCandidates';
const DETACH = '/panel/api/clients/bulkDetach';
const JSON_HEADERS = { headers: { 'Content-Type': 'application/json' } } as const;

interface DetachClientsModalProps {
  open: boolean;
  source: DBInbound | null;
  onClose: () => void;
  onDetached?: () => void;
}

export default function DetachClientsModal({
  open,
  source,
  ...callbacks
}: DetachClientsModalProps) {
  if (!open || !source) return null;
  return <DetachClientPicker key={source.id} id={source.id} tag={source.tag} {...callbacks} />;
}

function DetachClientPicker({
  id,
  tag,
  onClose,
  onDetached,
}: Pick<DetachClientsModalProps, 'onClose' | 'onDetached'> & { id: number; tag: string }) {
  const { t } = useTranslation();
  const [search, setSearch] = useState('');
  const [page, setPage] = useState(1);
  const [rows, setRows] = useState<CandidatePage>();
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState('');
  const [retry, setRetry] = useState(0);
  const [busy, setBusy] = useState<'freeze' | 'submit'>();
  const [frozen, setFrozen] = useState<FrozenSelection>();
  const [choices, setChoices] = useState(new Map<number, string>());
  const [exclusionPage, setExclusionPage] = useState(1);
  const [jobId, setJobId] = useState<string>();
  const [progress, setProgress] = useState<JobStatus>();
  const action = useRef<AbortController | undefined>(undefined);
  const requestId = useRef<string | undefined>(undefined);
  const scopeToken = frozen?.scopeToken;
  const selected = frozen ? frozen.total - choices.size : choices.size;
  const locked = Boolean(busy || jobId);
  const pageRows = rows?.items ?? [];

  useEffect(() => () => action.current?.abort(), []);

  useEffect(() => {
    const request = new AbortController();
    const timer = window.setTimeout(
      async () => {
        const response = await HttpUtil.get<CandidatePage>(
          CANDIDATES,
          { inboundId: id, page, search, scopeToken },
          { signal: request.signal, silent: true },
        );
        if (request.signal.aborted) return;
        if (response?.success && response.obj) {
          const lastPage = Math.max(1, Math.ceil(response.obj.total / PAGE_SIZE));
          if (page > lastPage) {
            setPage(lastPage);
            return;
          }
          setRows(response.obj);
          setLoadError('');
        } else {
          setRows(undefined);
          setLoadError(response?.msg || t('somethingWentWrong'));
        }
        setLoading(false);
      },
      search.trim() ? 220 : 0,
    );
    return () => {
      window.clearTimeout(timer);
      request.abort();
    };
  }, [id, page, search, scopeToken, retry, t]);

  function reloadPage() {
    setRows((previous) => (previous ? { ...previous, items: [] } : undefined));
    setLoadError('');
    setLoading(true);
  }

  function changeSelection(next: Map<number, string>) {
    setChoices(next);
    setExclusionPage((current) => Math.min(current, Math.max(1, Math.ceil(next.size / 10))));
    requestId.current = undefined;
  }

  function clearSelection() {
    if (frozen) reloadPage();
    setFrozen(undefined);
    changeSelection(new Map());
    setExclusionPage(1);
  }

  function pickPage(keys: React.Key[]) {
    const checked = new Set(keys);
    const next = new Map(choices);
    for (const row of pageRows) {
      if (frozen && !row.inScope) continue;
      if (checked.has(row.id) !== Boolean(frozen)) next.set(row.id, row.email);
      else next.delete(row.id);
    }
    changeSelection(next);
  }

  async function freeze() {
    if (action.current || locked) return;
    const operation = new AbortController();
    action.current = operation;
    setBusy('freeze');
    try {
      const response = await HttpUtil.post<FrozenSelection>(
        CANDIDATES + '/freeze',
        { inboundId: id },
        { ...JSON_HEADERS, signal: operation.signal, silent: true },
      );
      if (operation.signal.aborted) return;
      if (!response?.success || !response.obj?.scopeToken) {
        getMessage().error(response?.msg || t('somethingWentWrong'));
        return;
      }
      reloadPage();
      changeSelection(new Map());
      setExclusionPage(1);
      setFrozen(response.obj);
    } finally {
      action.current = undefined;
      if (!operation.signal.aborted) setBusy(undefined);
    }
  }

  async function submit() {
    if (action.current || (!jobId && selected <= 0)) return;
    const operation = new AbortController();
    action.current = operation;
    setBusy('submit');
    try {
      let job = jobId;
      if (!job) {
        const selection = frozen
          ? {
              mode: 'allMatching',
              scopeToken: frozen.scopeToken,
              excludedClientIds: [...choices.keys()],
            }
          : { mode: 'explicit', clientIds: [...choices.keys()] };
        requestId.current ??= RandomUtil.randomUUID();
        const response = await HttpUtil.post<{ jobId: string }>(
          DETACH,
          { inboundIds: [id], selection, requestId: requestId.current },
          { ...JSON_HEADERS, signal: operation.signal, silent: true },
        );
        if (operation.signal.aborted) return;
        if (!response?.success || !response.obj?.jobId) {
          getMessage().error(response?.msg || t('somethingWentWrong'));
          return;
        }
        job = response.obj.jobId;
        setJobId(job);
      }

      let failures = 0;
      const deadline = Date.now() + 6 * 60_000;
      while (!operation.signal.aborted && Date.now() < deadline) {
        const response = await HttpUtil.get<JobStatus>(
          DETACH + '/' + encodeURIComponent(job),
          undefined,
          { signal: operation.signal, silent: true },
        );
        if (operation.signal.aborted) return;
        if (!response?.success || !response.obj) {
          if (++failures >= 3) {
            getMessage().error(response?.msg || t('somethingWentWrong'));
            return;
          }
        } else {
          failures = 0;
          const status = response.obj;
          setProgress(status);
          if (!status.running) {
            setJobId(undefined);
            requestId.current = undefined;
            if (status.error && status.result?.detached) {
              getMessage().warning(status.error);
              onDetached?.();
              onClose();
              return;
            }
            if (status.result) {
              const { detached, skipped, errors, nodePending } = status.result;
              if (errors > 0)
                getMessage().warning(
                  t('pages.inbounds.detachClientsResultMixed', { detached, skipped, errors }),
                );
              else
                getMessage().success(
                  t('pages.inbounds.detachClientsResult', { detached, skipped }),
                );
              if (nodePending) getMessage().warning(t('pages.inbounds.detachNodePending'));
            }
            if (status.error || !status.result) {
              getMessage().error(status.error || t('somethingWentWrong'));
              return;
            }
            onDetached?.();
            onClose();
            return;
          }
        }
        await PromiseUtil.sleep(750);
      }
      if (!operation.signal.aborted) getMessage().error(t('somethingWentWrong'));
    } finally {
      action.current = undefined;
      if (!operation.signal.aborted) setBusy(undefined);
    }
  }

  const columns: ColumnsType<ClientRow> = [
    { title: t('pages.inbounds.email'), dataIndex: 'email', ellipsis: true },
    { title: t('comment'), dataIndex: 'comment', ellipsis: true },
    {
      title: t('enable'),
      dataIndex: 'enable',
      width: 90,
      render: (enabled: boolean) =>
        enabled ? (
          <Tag color="success">{t('enable')}</Tag>
        ) : (
          <Tag>{t('pages.inbounds.attachClientsStatusDisabled')}</Tag>
        ),
    },
  ];
  const selectedKeys = pageRows
    .filter((row) => (frozen ? row.inScope && !choices.has(row.id) : choices.has(row.id)))
    .map((row) => row.id);

  return (
    <Modal
      open
      onCancel={() => {
        if (!busy) onClose();
      }}
      onOk={submit}
      okButtonProps={{
        danger: true,
        disabled: busy === 'freeze' || (!jobId && selected <= 0),
        loading: busy === 'submit',
      }}
      cancelButtonProps={{ disabled: Boolean(busy) }}
      okText={t(jobId ? 'refresh' : 'pages.inbounds.detachClients')}
      cancelText={t('cancel')}
      title={t('pages.inbounds.detachClientsTitle', { remark: tag })}
      width={680}
    >
      <Space orientation="vertical" size="small" style={{ width: '100%' }}>
        <Typography.Text strong>{t('pages.inbounds.detachClientsSelectLabel')}</Typography.Text>
        {rows && (
          <Typography.Paragraph type="secondary">
            {t('pages.inbounds.detachClientsDesc', { count: rows.attached })}
          </Typography.Paragraph>
        )}
        <Input.Search
          allowClear
          aria-label={t('search')}
          disabled={locked}
          maxLength={128}
          value={search}
          onChange={(event) => {
            reloadPage();
            setPage(1);
            setSearch(event.target.value);
          }}
          placeholder={t('pages.inbounds.attachClientsSearchPlaceholder')}
        />
        {loadError && (
          <Alert
            type="error"
            title={loadError}
            action={
              <Button
                size="small"
                onClick={() => {
                  reloadPage();
                  setRetry(retry + 1);
                }}
              >
                {t('refresh')}
              </Button>
            }
          />
        )}
        <Space wrap>
          <Button
            disabled={locked || loading || !pageRows.some((row) => !frozen || row.inScope)}
            onClick={() => pickPage(pageRows.map((row) => row.id))}
          >
            {t('pages.inbounds.attachSelectPage')}
          </Button>
          <Button
            disabled={locked || loading || Boolean(frozen) || !rows?.attached}
            onClick={freeze}
            loading={busy === 'freeze'}
          >
            {t('pages.inbounds.detachSelectAll')}
          </Button>
          <Button disabled={locked || (!frozen && !choices.size)} onClick={clearSelection}>
            {t('pages.inbounds.attachClearSelection')}
          </Button>
          <Typography.Text aria-live="polite">
            {t('pages.inbounds.selectedCount', { count: selected })}
          </Typography.Text>
        </Space>
        {frozen && choices.size > 0 && (
          <details>
            <summary>
              {t('pages.inbounds.attachExcludedClients')} ({choices.size})
            </summary>
            {Array.from(choices)
              .slice((exclusionPage - 1) * 10, exclusionPage * 10)
              .map(([clientId, email]) => (
                <Button
                  key={clientId}
                  size="small"
                  disabled={locked}
                  onClick={() => {
                    const next = new Map(choices);
                    next.delete(clientId);
                    changeSelection(next);
                  }}
                >
                  {t('pages.inbounds.attachRestoreClient', { email })}
                </Button>
              ))}
            <Pagination
              size="small"
              current={exclusionPage}
              pageSize={10}
              total={choices.size}
              hideOnSinglePage
              showSizeChanger={false}
              onChange={setExclusionPage}
            />
          </details>
        )}
        {progress && (
          <Progress
            aria-label={t('pages.inbounds.detachClients')}
            percent={Math.floor((progress.processed * 100) / Math.max(1, progress.total))}
            status={progress.error ? 'exception' : progress.running ? 'active' : 'success'}
          />
        )}
        <Table<ClientRow>
          size="small"
          rowKey="id"
          columns={columns}
          dataSource={pageRows}
          loading={loading}
          pagination={false}
          virtual
          scroll={{ x: 540, y: 280 }}
          rowSelection={{
            hideSelectAll: true,
            columnTitle: (
              <span
                style={{
                  position: 'absolute',
                  width: 1,
                  height: 1,
                  overflow: 'hidden',
                  clipPath: 'inset(50%)',
                }}
              >
                {t('pages.inbounds.detachClientsSelectLabel')}
              </span>
            ),
            selectedRowKeys: selectedKeys,
            getCheckboxProps: (row) => ({
              disabled: locked || Boolean(frozen && !row.inScope),
              'aria-label': row.email,
            }),
            onChange: pickPage,
          }}
        />
        <Pagination
          current={page}
          pageSize={PAGE_SIZE}
          total={rows?.total ?? 0}
          showSizeChanger={false}
          disabled={locked || loading}
          onChange={(next) => {
            reloadPage();
            setPage(next);
          }}
        />
      </Space>
    </Modal>
  );
}

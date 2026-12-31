import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Alert, Button, Descriptions, Empty, Modal, Space, Spin, Table, Tag, Tooltip } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { CopyOutlined, LeftOutlined, ReloadOutlined, RightOutlined } from '@ant-design/icons';

import { NodePendingDeletesPageSchema } from '@/generated/zod';
import type {
  NodePendingDeleteItem,
  NodePendingDeletesPage,
  NodePendingDeletesSummary,
} from '@/generated/zod';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import { ClipboardManager, HttpUtil } from '@/utils';
import { getMessage } from '@/utils/messageBus';
import './NodePendingDeletesModal.css';

interface NodePendingDeletesModalProps {
  node?: { id: number; name?: string };
  onClose: () => void;
}

const PAGE_LIMIT = 50;

function reasonColor(reason: string): string {
  switch (reason) {
    case 'receiver_identity_mismatch':
      return 'error';
    case 'original_identity_unavailable':
      return 'warning';
    case 'bound_peer_required':
      return 'orange';
    case 'ordinary':
      return 'processing';
    default:
      return 'default';
  }
}

function reasonI18nKey(reason: string): string {
  switch (reason) {
    case 'ordinary':
      return 'pages.nodes.pendingDeletes.reasons.ordinary';
    case 'receiver_identity_mismatch':
      return 'pages.nodes.pendingDeletes.reasons.receiverIdentityMismatch';
    case 'original_identity_unavailable':
      return 'pages.nodes.pendingDeletes.reasons.originalIdentityUnavailable';
    case 'bound_peer_required':
      return 'pages.nodes.pendingDeletes.reasons.boundPeerRequired';
    default:
      return 'pages.nodes.pendingDeletes.reasons.unknownReason';
  }
}

function stageI18nKey(stage: string): string {
  switch (stage) {
    case 'verification_only':
      return 'pages.nodes.pendingDeletes.stages.verificationOnly';
    case 'bound':
      return 'pages.nodes.pendingDeletes.stages.bound';
    default:
      return 'pages.nodes.pendingDeletes.stages.unbound';
  }
}

interface PendingDeletesRequest {
  afterEmail: string;
  includeSummary: boolean;
  targetStack: string[];
  nonce: number;
}

export default function NodePendingDeletesModal({ node, onClose }: NodePendingDeletesModalProps) {
  const { t, i18n } = useTranslation();
  const { isMobile } = useMediaQuery();
  const nodeId = node?.id;

  const [shownId, setShownId] = useState(nodeId);
  const [loading, setLoading] = useState(nodeId !== undefined);
  const [error, setError] = useState<{ message?: string } | null>(null);
  const [page, setPage] = useState<NodePendingDeletesPage | null>(null);
  const [summary, setSummary] = useState<NodePendingDeletesSummary | null>(null);
  const [cursorStack, setCursorStack] = useState<string[]>(['']);
  const [request, setRequest] = useState<PendingDeletesRequest>({
    afterEmail: '',
    includeSummary: true,
    targetStack: [''],
    nonce: 0,
  });

  if (nodeId !== shownId) {
    setShownId(nodeId);
    setPage(null);
    setSummary(null);
    setError(null);
    setCursorStack(['']);
    setLoading(nodeId !== undefined);
    setRequest((prev) => ({
      afterEmail: '',
      includeSummary: true,
      targetStack: [''],
      nonce: prev.nonce + 1,
    }));
  }

  const requestSeqRef = useRef(0);

  const formatTime = useMemo(() => {
    const formatter = new Intl.DateTimeFormat(i18n.language, {
      dateStyle: 'short',
      timeStyle: 'medium',
    });
    return (ms?: number | null): string | null => {
      if (ms == null || !Number.isFinite(ms) || ms <= 0) return null;
      return formatter.format(ms);
    };
  }, [i18n.language]);

  useEffect(() => {
    if (nodeId === undefined) return undefined;
    const controller = new AbortController();
    const seq = ++requestSeqRef.current;

    const load = async () => {
      try {
        const body: { afterEmail?: string; limit: number; includeSummary: boolean } = {
          limit: PAGE_LIMIT,
          includeSummary: request.includeSummary,
        };
        if (request.afterEmail !== '') {
          body.afterEmail = request.afterEmail;
        }
        const msg = await HttpUtil.post(`/panel/api/nodes/pendingDeletes/${nodeId}`, body, {
          headers: { 'Content-Type': 'application/json' },
          signal: controller.signal,
          silent: true,
        });
        if (controller.signal.aborted || requestSeqRef.current !== seq) return;
        if (!msg.success || msg.obj == null) {
          setError({ message: msg.msg || undefined });
          return;
        }
        const parsed = NodePendingDeletesPageSchema.safeParse(msg.obj);
        if (!parsed.success) {
          setError({});
          return;
        }
        setError(null);
        setPage(parsed.data);
        setCursorStack(request.targetStack);
        if (parsed.data.summary) {
          setSummary(parsed.data.summary);
        }
      } catch {
        if (controller.signal.aborted || requestSeqRef.current !== seq) return;
        setError({});
      } finally {
        if (!controller.signal.aborted && requestSeqRef.current === seq) {
          setLoading(false);
        }
      }
    };

    void load();
    return () => {
      controller.abort();
    };
  }, [nodeId, request]);

  const handleRefresh = () => {
    if (nodeId === undefined) return;
    setError(null);
    setLoading(true);
    setRequest((prev) => ({
      afterEmail: '',
      includeSummary: true,
      targetStack: [''],
      nonce: prev.nonce + 1,
    }));
  };

  const handleNext = () => {
    if (nodeId === undefined || !page?.hasMore || !page.nextCursor) return;
    const nextCursor = page.nextCursor;
    setError(null);
    setLoading(true);
    setRequest((prev) => ({
      afterEmail: nextCursor,
      includeSummary: false,
      targetStack: [...cursorStack, nextCursor],
      nonce: prev.nonce + 1,
    }));
  };

  const handlePrevious = () => {
    if (nodeId === undefined || cursorStack.length <= 1) return;
    const nextStack = cursorStack.slice(0, -1);
    const prevCursor = nextStack[nextStack.length - 1] ?? '';
    setError(null);
    setLoading(true);
    setRequest((prev) => ({
      afterEmail: prevCursor,
      includeSummary: prevCursor === '',
      targetStack: nextStack,
      nonce: prev.nonce + 1,
    }));
  };

  const handleCopyEmail = useCallback(
    async (email: string) => {
      const ok = await ClipboardManager.copyText(email);
      if (ok) {
        getMessage().success(t('pages.nodes.pendingDeletes.emailCopied'));
      } else {
        getMessage().warning(t('pages.nodes.pendingDeletes.copyFailed'));
      }
    },
    [t],
  );

  const renderRetryTime = useCallback(
    (nextRetryAfterAt?: number | null) => {
      if (nextRetryAfterAt == null || nextRetryAfterAt <= Date.now()) {
        return t('pages.nodes.pendingDeletes.eligibleNow');
      }
      return <bdi>{formatTime(nextRetryAfterAt)}</bdi>;
    },
    [formatTime, t],
  );

  const columns: ColumnsType<NodePendingDeleteItem> = useMemo(
    () => [
      {
        key: 'email',
        dataIndex: 'email',
        title: t('pages.nodes.pendingDeletes.emailColumn'),
        render: (email: string) => (
          <span className="node-pending-delete-email">
            <code className="node-pending-delete-code">
              <bdi>{email}</bdi>
            </code>
            <Tooltip title={t('pages.nodes.pendingDeletes.copyEmail')}>
              <Button
                type="text"
                size="small"
                aria-label={`${t('pages.nodes.pendingDeletes.copyEmail')}: ${email}`}
                icon={<CopyOutlined aria-hidden />}
                onClick={() => void handleCopyEmail(email)}
              />
            </Tooltip>
          </span>
        ),
      },
      {
        key: 'reason',
        dataIndex: 'reason',
        title: t('pages.nodes.pendingDeletes.reasonColumn'),
        render: (reason: string) => (
          <Tag color={reasonColor(reason)}>{t(reasonI18nKey(reason))}</Tag>
        ),
      },
      {
        key: 'bindingStage',
        dataIndex: 'bindingStage',
        title: t('pages.nodes.pendingDeletes.stageColumn'),
        render: (stage: string) => <Tag>{t(stageI18nKey(stage))}</Tag>,
      },
      {
        key: 'queuedAt',
        dataIndex: 'queuedAt',
        title: t('pages.nodes.pendingDeletes.queuedAtColumn'),
        render: (queuedAt?: number | null) => {
          const text = formatTime(queuedAt);
          return text ? <bdi>{text}</bdi> : t('pages.nodes.pendingDeletes.unknownTime');
        },
      },
      {
        key: 'lastAttemptAt',
        dataIndex: 'lastAttemptAt',
        title: t('pages.nodes.pendingDeletes.lastAttemptColumn'),
        render: (lastAttemptAt?: number | null) => {
          const text = formatTime(lastAttemptAt);
          return text ? <bdi>{text}</bdi> : t('pages.nodes.pendingDeletes.neverAttempted');
        },
      },
      {
        key: 'nextRetryAfterAt',
        dataIndex: 'nextRetryAfterAt',
        title: t('pages.nodes.pendingDeletes.nextRetryColumn'),
        render: (nextRetryAfterAt?: number | null) => renderRetryTime(nextRetryAfterAt),
      },
    ],
    [formatTime, handleCopyEmail, renderRetryTime, t],
  );

  const reasonBadges = useMemo(() => {
    if (!summary) return [];
    const counts = summary.countsByReason;
    return [
      { key: 'receiver_identity_mismatch', count: counts.receiverIdentityMismatch },
      { key: 'original_identity_unavailable', count: counts.originalIdentityUnavailable },
      { key: 'bound_peer_required', count: counts.boundPeerRequired },
      { key: 'ordinary', count: counts.ordinary },
      { key: 'other', count: counts.other },
    ].filter((entry) => entry.count > 0);
  }, [summary]);

  const oldestLabel =
    summary && summary.totalPending > 0
      ? (formatTime(summary.oldestQueuedAt) ?? t('pages.nodes.pendingDeletes.unknownTime'))
      : '—';

  const nextSummaryRetryLabel =
    !summary || summary.totalPending === 0 ? '—' : renderRetryTime(summary.nextRetryAfterAt);

  return (
    <Modal
      open={node !== undefined}
      onCancel={onClose}
      destroyOnHidden
      width={isMobile ? '95vw' : 880}
      title={
        <div className="node-pending-deletes-title">
          <span>
            {t('pages.nodes.pendingDeletes.title')}
            {node?.name ? (
              <>
                {' · '}
                <bdi>{node.name}</bdi>
              </>
            ) : null}
          </span>
          <Button
            size="small"
            icon={<ReloadOutlined aria-hidden />}
            loading={loading}
            onClick={handleRefresh}
          >
            {t('pages.nodes.pendingDeletes.refresh')}
          </Button>
        </div>
      }
      footer={
        <div className="node-pending-deletes-footer">
          <Space>
            <Button
              size="small"
              icon={<LeftOutlined aria-hidden />}
              disabled={loading || cursorStack.length <= 1}
              onClick={handlePrevious}
            >
              {t('pages.nodes.pendingDeletes.previous')}
            </Button>
            <span className="node-pending-deletes-page-num">
              {t('pages.nodes.pendingDeletes.pageInfo', { page: cursorStack.length })}
            </span>
            <Button
              size="small"
              icon={<RightOutlined aria-hidden />}
              iconPlacement="end"
              disabled={loading || !page?.hasMore || !page?.nextCursor}
              onClick={handleNext}
            >
              {t('pages.nodes.pendingDeletes.next')}
            </Button>
          </Space>
          <Button onClick={onClose}>{t('pages.nodes.pendingDeletes.close')}</Button>
        </div>
      }
    >
      <div className="node-pending-deletes-body">
        {error && (
          <Alert
            type="error"
            showIcon
            title={error.message || t('pages.nodes.pendingDeletes.loadError')}
            action={
              <Button size="small" onClick={handleRefresh}>
                {t('pages.nodes.pendingDeletes.refresh')}
              </Button>
            }
          />
        )}

        {summary && (!error || (page?.items.length ?? 0) > 0) && (
          <Descriptions
            size="small"
            bordered
            column={{ xs: 1, sm: 2, md: 4 }}
            items={[
              {
                key: 'total',
                label: t('pages.nodes.pendingDeletes.totalPending'),
                children: summary.totalPending,
              },
              {
                key: 'quarantined',
                label: t('pages.nodes.pendingDeletes.quarantined'),
                children: summary.quarantined,
              },
              {
                key: 'oldest',
                label: t('pages.nodes.pendingDeletes.oldestQueued'),
                children: oldestLabel === '—' ? '—' : <bdi>{oldestLabel}</bdi>,
              },
              {
                key: 'nextRetry',
                label: (
                  <Tooltip title={t('pages.nodes.pendingDeletes.earliestRetryHint')}>
                    <span>{t('pages.nodes.pendingDeletes.earliestRetry')}</span>
                  </Tooltip>
                ),
                children: nextSummaryRetryLabel,
              },
            ]}
          />
        )}

        {reasonBadges.length > 0 && (!error || (page?.items.length ?? 0) > 0) && (
          <div className="node-pending-deletes-reasons">
            {reasonBadges.map((entry) => (
              <Tag key={entry.key} color={reasonColor(entry.key)}>
                {t(reasonI18nKey(entry.key))}: {entry.count}
              </Tag>
            ))}
          </div>
        )}

        {(page?.items.length ?? 0) > 0 ? (
          <Table<NodePendingDeleteItem>
            size="small"
            rowKey="email"
            loading={loading}
            pagination={false}
            columns={columns}
            dataSource={page?.items}
            scroll={{ x: 'max-content' }}
          />
        ) : loading ? (
          <div className="node-pending-deletes-loading">
            <Spin />
          </div>
        ) : !error && page !== null ? (
          <Table<NodePendingDeleteItem>
            size="small"
            rowKey="email"
            pagination={false}
            columns={columns}
            dataSource={[]}
            scroll={{ x: 'max-content' }}
            locale={{
              emptyText: (
                <Empty
                  image={Empty.PRESENTED_IMAGE_SIMPLE}
                  description={
                    <div className="node-pending-deletes-empty">
                      <div>
                        {cursorStack.length > 1
                          ? t('pages.nodes.pendingDeletes.emptyLaterPageTitle')
                          : t('pages.nodes.pendingDeletes.emptyTitle')}
                      </div>
                      <small>
                        {cursorStack.length > 1
                          ? t('pages.nodes.pendingDeletes.emptyLaterPageNote')
                          : t('pages.nodes.pendingDeletes.emptyNote')}
                      </small>
                    </div>
                  }
                />
              ),
            }}
          />
        ) : null}

        <Alert
          type="info"
          showIcon
          title={t('pages.nodes.pendingDeletes.guidanceTitle')}
          description={
            <ul className="node-pending-deletes-guidance">
              <li>{t('pages.nodes.pendingDeletes.guidanceAbsent')}</li>
              <li>{t('pages.nodes.pendingDeletes.guidanceOriginal')}</li>
              <li>{t('pages.nodes.pendingDeletes.guidanceAttach')}</li>
              <li>{t('pages.nodes.pendingDeletes.guidanceUnresolved')}</li>
              <li>{t('pages.nodes.pendingDeletes.guidanceWarning')}</li>
            </ul>
          }
        />
      </div>
    </Modal>
  );
}

import { useEffect, useState } from 'react';
import { Alert, Button, Descriptions, Form, Modal, Popconfirm, Progress, Space } from 'antd';
import { useTranslation } from 'react-i18next';

import type { NodeRecord } from '@/api/queries/useNodesQuery';
import { NativeSelect } from '@/components/form/NativeSelect';
import type { DBInbound } from '@/models/dbinbound';
import { NODE_ELIGIBLE_PROTOCOLS } from '@/lib/xray/node-protocols';
import { HttpUtil } from '@/utils';
import type { InboundMovePreview, InboundMoveStatus } from '@/generated/types';

const steps = [
  'reserve_source',
  'reserve_destination',
  'capture_source',
  'stage_destination',
  'validate_destination',
  'quiesce_source',
  'verify_destination',
  'finalize_ownership',
  'cleanup_source',
  'release_source',
  'release_destination',
];

const route = '/panel/api/inbounds/move';
const JSON_HEADERS = { headers: { 'Content-Type': 'application/json' } } as const;

interface Props {
  record: DBInbound;
  nodes: NodeRecord[];
  onClose: () => void;
  onMoved: () => Promise<unknown>;
}

export default function MoveInboundModal({ record, nodes, onClose, onMoved }: Props) {
  const { t } = useTranslation();
  const [sourceID, setSourceID] = useState(record.nodeId ?? 0);
  const [target, setTarget] = useState<number>();
  const [preview, setPreview] = useState<InboundMovePreview | null>(null);
  const [status, setStatus] = useState<InboundMoveStatus | null>(null);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  // Kept apart: a status that could not be read says nothing about the move.
  const [statusError, setStatusError] = useState('');
  const [ignoredOperation, setIgnoredOperation] = useState<string>();
  const terminal = status?.phase === 'completed' || status?.phase === 'cancelled';
  const running = status?.phase === 'executing' || status?.phase === 'cleanup_pending';
  const abortable =
    status?.phase === 'aborting' ||
    (status?.phase === 'recovery_required' &&
      [
        'reserve_source',
        'reserve_destination',
        'capture_source',
        'stage_destination',
        'validate_destination',
      ].includes(status.step));

  // A cancelled reservation asks both servers first when the panel restarted since.
  const stuck =
    status?.phase === 'recovery_required' ||
    status?.phase === 'aborting' ||
    (status?.phase === 'reserved' && !!error);
  const changedHosts = !!status && steps.indexOf(status.step) > steps.indexOf('finalize_ownership');

  useEffect(() => {
    // Do not let a status response issued before a mutation overwrite its
    // result. Read again immediately once the mutation has settled.
    if (busy) return;
    let disposed = false;
    let timer: ReturnType<typeof setTimeout>;
    async function readStatus() {
      const reply = await HttpUtil.get<InboundMoveStatus>(
        `${route}/${record.id}/status`,
        undefined,
        { silent: true },
      );
      if (disposed) return;
      setLoading(false);
      if (!reply.success) {
        setStatusError(reply.msg);
        timer = setTimeout(() => void readStatus(), 2000);
        return;
      }
      setStatusError('');
      const phase = reply.obj?.phase;
      if (ignoredOperation && reply.obj?.operationId === ignoredOperation) {
        timer = setTimeout(() => void readStatus(), 2000);
        return;
      }
      setStatus(reply.obj);
      if (phase === 'completed') {
        await onMoved();
      } else if (phase !== 'cancelled') {
        timer = setTimeout(() => void readStatus(), 2000);
      }
    }
    void readStatus();
    return () => {
      disposed = true;
      clearTimeout(timer);
    };
  }, [record.id, onMoved, ignoredOperation, busy]);

  const destinations = [
    { value: 0, label: t('pages.inbounds.move.master') },
    ...nodes
      .filter((node) => node.enable && record.protocol in NODE_ELIGIBLE_PROTOCOLS)
      .map((node) => ({ value: node.id, label: node.name ?? String(node.id) })),
  ].filter((option) => option.value !== sourceID);
  const nodeName = (id: number) =>
    id === 0
      ? t('pages.inbounds.move.master')
      : (nodes.find((node) => node.id === id)?.name ?? String(id));

  async function prepare(reserve: boolean) {
    if (target == null || busy) return;
    setBusy(true);
    setError('');
    try {
      const data = { destinationId: target, snapshotDigest: preview?.snapshotDigest };
      if (reserve) {
        const result = await HttpUtil.post<InboundMoveStatus>(
          `${route}/${record.id}/reserve`,
          data,
          { ...JSON_HEADERS, silent: true },
        );
        if (result.success) {
          setStatus(result.obj);
        } else {
          setError(result.msg);
          setPreview(null);
        }
      } else {
        const result = await HttpUtil.post<InboundMovePreview>(
          `${route}/${record.id}/preview`,
          data,
          { ...JSON_HEADERS, silent: true },
        );
        if (result.success) setPreview(result.obj);
        else setError(result.msg);
      }
    } finally {
      setBusy(false);
    }
  }

  async function change(action: 'start' | 'cancel' | 'recover' | 'abandon') {
    if (!status || busy) return;
    setBusy(true);
    setError('');
    try {
      const result = await HttpUtil.post(
        `${route}/operation/${status.operationId}/${action}`,
        undefined,
        { silent: true },
      );
      if (!result.success) setError(result.msg);
      else if (action === 'start') setStatus({ ...status, phase: 'executing' });
      else if (action === 'cancel') setStatus({ ...status, phase: 'cancelled', step: '' });
      else if (action === 'abandon') await onMoved();
    } finally {
      setBusy(false);
    }
  }

  async function enroll(nodeID: number) {
    setBusy(true);
    setError('');
    try {
      const result = await HttpUtil.post(`${route}/enroll/${nodeID}`, undefined, { silent: true });
      if (!result.success) setError(result.msg);
      else setPreview(null);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      open
      title={t('pages.inbounds.move.title')}
      onCancel={onClose}
      loading={loading}
      footer={
        <Space wrap>
          <Button onClick={onClose}>{t('close')}</Button>
          {terminal && (
            <Button
              onClick={() => {
                setIgnoredOperation(status.operationId);
                setSourceID(
                  status.phase === 'completed' ? status.targetNodeId : status.sourceNodeId,
                );
                setTarget(undefined);
                setStatus(null);
                setPreview(null);
                setError('');
              }}
            >
              {t('pages.inbounds.move.new')}
            </Button>
          )}
          {!status && (
            <Button
              type="primary"
              disabled={target == null}
              loading={busy}
              onClick={() => void prepare(!!preview)}
            >
              {preview ? t('pages.inbounds.move.reserve') : t('pages.inbounds.move.preview')}
            </Button>
          )}
          {status?.phase === 'reserved' && (
            <>
              <Button disabled={busy} onClick={() => void change('cancel')}>
                {t('cancel')}
              </Button>
              <Button type="primary" loading={busy} onClick={() => void change('start')}>
                {t('pages.inbounds.move.start')}
              </Button>
            </>
          )}
          {abortable && (
            <Button danger disabled={busy} onClick={() => void change('cancel')}>
              {t('pages.inbounds.move.safeAbort')}
            </Button>
          )}
          {stuck && (
            <Popconfirm
              title={t('pages.inbounds.move.abandon')}
              description={t('pages.inbounds.move.abandonConfirm', {
                name: nodeName(changedHosts ? status.targetNodeId : status.sourceNodeId),
              })}
              styles={{ root: { maxWidth: 360 } }}
              okText={t('pages.inbounds.move.abandon')}
              cancelText={t('cancel')}
              onConfirm={() => void change('abandon')}
            >
              <Button danger disabled={busy}>
                {t('pages.inbounds.move.abandon')}
              </Button>
            </Popconfirm>
          )}
          {status?.phase === 'recovery_required' && (
            <Button loading={busy} onClick={() => void change('recover')}>
              {t('pages.inbounds.move.recover')}
            </Button>
          )}
        </Space>
      }
    >
      <Space vertical size="middle" style={{ width: '100%' }}>
        <Alert type="info" title={t('pages.inbounds.move.policy')} />
        {(error || statusError) && <Alert showIcon type="error" title={error || statusError} />}
        {!status && (
          <Form layout="vertical">
            <Form.Item label={t('pages.inbounds.move.destination')} htmlFor="inbound-move-target">
              <NativeSelect
                id="inbound-move-target"
                options={destinations}
                value={target}
                disabled={busy}
                onChange={(value) => {
                  setTarget(value);
                  setPreview(null);
                  setError('');
                }}
              />
            </Form.Item>
            {error &&
              [sourceID, target]
                .filter((id): id is number => id != null && id > 0)
                .map((id) => (
                  <Button key={id} disabled={busy} onClick={() => void enroll(id)}>
                    {t('pages.inbounds.move.enroll', { name: nodeName(id) })}
                  </Button>
                ))}
          </Form>
        )}
        {preview && !terminal && (
          <Descriptions
            column={1}
            items={[
              {
                key: 'source',
                label: t('pages.inbounds.move.source'),
                children: preview.sourceName,
              },
              {
                key: 'target',
                label: t('pages.inbounds.move.destination'),
                children: preview.targetName,
              },
              {
                key: 'endpoint',
                label: t('pages.inbounds.move.endpoint'),
                children: (
                  <bdi>
                    {preview.sourceAddress || preview.sourceName}:{preview.port} →{' '}
                    {preview.targetAddress || preview.targetName}:{preview.port}
                  </bdi>
                ),
              },
              { key: 'clients', label: t('clients'), children: preview.clientCount },
            ]}
          />
        )}
        {running && status && (
          <Progress
            percent={Math.round((Math.max(steps.indexOf(status.step), 0) / steps.length) * 100)}
            aria-label={t('pages.inbounds.move.progress')}
          />
        )}
        {status?.phase === 'aborting' && (
          <Alert type="warning" title={t('pages.inbounds.move.aborting')} />
        )}
        {status?.phase === 'cleanup_pending' && (
          <Alert type="warning" title={t('pages.inbounds.move.cleanup')} />
        )}
        {status?.phase === 'recovery_required' && (
          <Alert type="warning" title={t('pages.inbounds.move.recovery')} />
        )}
        {status?.phase === 'completed' && (
          <Alert
            showIcon
            type="success"
            title={t('pages.inbounds.move.completed', { name: nodeName(status.targetNodeId) })}
          />
        )}
        {status?.phase === 'cancelled' && (
          <Alert type="info" title={t('pages.inbounds.move.cancelled')} />
        )}
      </Space>
    </Modal>
  );
}

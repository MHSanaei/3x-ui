import { useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { keepPreviousData, useQuery } from '@tanstack/react-query';
import { Alert, Button, Pagination, Space, Spin, message } from 'antd';
import { DownloadOutlined } from '@ant-design/icons';

import { INBOUND_PEER_PAGE_SIZE, fetchInboundInfo } from '@/api/inboundInfo';
import { keys } from '@/api/queryKeys';
import { allHostsExcluded } from '@/lib/hosts/host-link';
import { DBInbound, type DBInboundInit } from '@/models/dbinbound';

import InboundInfoModal from './InboundInfoModal';
import type { InboundInfoModalProps } from './types';

type PagedInboundInfoModalProps = Omit<InboundInfoModalProps, 'dbInbound'> & {
  inboundID: number;
  projectInbound: (inbound: DBInbound) => DBInbound;
};

export default function PagedInboundInfoModal({
  inboundID,
  projectInbound,
  ...props
}: PagedInboundInfoModalProps) {
  const { t } = useTranslation();
  const [page, setPage] = useState(1);
  const [exporting, setExporting] = useState(false);
  const exportRequest = useRef<AbortController | null>(null);
  const [messages, holder] = message.useMessage();
  const info = useQuery({
    queryKey: [...keys.inbounds.root(), 'info', inboundID, page],
    queryFn: ({ signal }) => fetchInboundInfo(inboundID, page, signal),
    enabled: props.open,
    gcTime: 0,
    retry: false,
    placeholderData: keepPreviousData,
    refetchOnWindowFocus: false,
  });
  const data = info.data;
  const inbound = useMemo(
    () => (data ? projectInbound(new DBInbound(data.inbound as DBInboundInit)) : null),
    [data, projectInbound],
  );
  useEffect(() => {
    return () => exportRequest.current?.abort();
  }, []);
  const maxPage = Math.max(1, Math.ceil((data?.totalPeers ?? 0) / INBOUND_PEER_PAGE_SIZE));
  if (data && !info.isPlaceholderData && !info.isError && page > maxPage) setPage(maxPage);

  async function exportAll() {
    if (exportRequest.current) return;
    const controller = new AbortController();
    exportRequest.current = controller;
    setExporting(true);
    try {
      const { buildInboundPeerArchive, saveInboundPeerArchive } = await import('./peerExport');
      const archive = await buildInboundPeerArchive(inboundID, props, controller.signal);
      if (!controller.signal.aborted) saveInboundPeerArchive(archive, inboundID);
    } catch {
      if (!controller.signal.aborted) messages.error(t('somethingWentWrong'));
    } finally {
      exportRequest.current = null;
      if (!controller.signal.aborted) setExporting(false);
    }
  }

  const total = data?.totalPeers ?? 0;
  const isTunnel = inbound?.isWireguard || inbound?.isAmneziawg;
  const canExport = !allHostsExcluded(props.hosts ?? [], inboundID);
  const peerTools =
    isTunnel && total > 0 ? (
      <Space wrap style={{ marginBlockEnd: 12 }}>
        <Pagination
          size="small"
          current={page}
          total={total}
          pageSize={INBOUND_PEER_PAGE_SIZE}
          showSizeChanger={false}
          onChange={setPage}
        />
        {canExport && (
          <Button
            icon={<DownloadOutlined aria-hidden />}
            loading={exporting}
            onClick={() => void exportAll()}
          >
            {t('pages.inbounds.info.exportAllPeers')}
          </Button>
        )}
      </Space>
    ) : null;
  const feedback = (
    <>
      {holder}
      {info.isPending && <Spin />}
      {info.isError && (
        <Alert
          showIcon
          type="error"
          title={info.error.message || t('somethingWentWrong')}
          action={<Button onClick={() => void info.refetch()}>{t('refresh')}</Button>}
        />
      )}
    </>
  );
  return (
    <InboundInfoModal
      {...props}
      dbInbound={inbound}
      peerOffset={data?.peerOffset}
      peerEndpoints={data?.peerEndpoints}
      peerTools={peerTools}
      feedback={feedback}
      loading={info.isFetching}
    />
  );
}

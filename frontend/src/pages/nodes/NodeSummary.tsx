import { useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import { Card, Col, Row, Statistic, Tooltip } from 'antd';
import {
  ArrowDownOutlined,
  ArrowUpOutlined,
  CheckCircleOutlined,
  CloseCircleOutlined,
  CloudServerOutlined,
  TeamOutlined,
  ThunderboltOutlined,
} from '@ant-design/icons';

import { summarizeNodes } from '@/api/queries/useNodesQuery';
import type { NodeRecord } from '@/api/queries/useNodesQuery';
import type { NodeFleetCounts } from '@/generated/types';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import { useSpeedFormatter } from '@/hooks/useSpeedUnit';
import { liveTelemetry, useTelemetryClock } from './fleetTelemetry';

interface NodeSummaryProps {
  nodes: NodeRecord[];
  fleet?: NodeFleetCounts;
  nodesUpdatedAt?: number;
}

export default function NodeSummary({ nodes, fleet, nodesUpdatedAt }: NodeSummaryProps) {
  const { t, i18n } = useTranslation();
  const { isMobile } = useMediaQuery();
  const totals = useMemo(() => summarizeNodes(nodes), [nodes]);
  const samples = useMemo(() => nodes.map((node) => node.telemetry), [nodes]);
  const now = useTelemetryClock(samples, nodesUpdatedAt);
  const speed = useMemo(() => {
    let up: number | undefined;
    let down: number | undefined;
    for (const node of nodes) {
      const sample = liveTelemetry(node, now, nodesUpdatedAt);
      if (typeof sample?.netUp === 'number') up = (up ?? 0) + sample.netUp;
      if (typeof sample?.netDown === 'number') down = (down ?? 0) + sample.netDown;
    }
    return { up, down };
  }, [nodes, now, nodesUpdatedAt]);
  const count = new Intl.NumberFormat(i18n.language);
  const onlineLabel =
    fleet?.onlineComplete === false ? t('pages.nodes.onlineIncomplete') : t('online');
  const formatSpeed = useSpeedFormatter();
  const rate = (bytesPerSecond?: number) =>
    bytesPerSecond == null ? '—' : formatSpeed(bytesPerSecond);

  return (
    <Card size="small" hoverable className="summary-card">
      <Row gutter={[16, isMobile ? 16 : 12]}>
        <Col xs={12} md={6} lg={3}>
          <Statistic
            title={t('pages.nodes.totalNodes')}
            value={String(totals.total)}
            prefix={<CloudServerOutlined aria-hidden />}
          />
        </Col>
        <Col xs={12} md={6} lg={3}>
          <Statistic
            title={t('pages.nodes.onlineNodes')}
            value={String(totals.online)}
            prefix={
              <CheckCircleOutlined aria-hidden style={{ color: 'var(--ant-color-success)' }} />
            }
          />
        </Col>
        <Col xs={12} md={6} lg={3}>
          <Statistic
            title={t('pages.nodes.offlineNodes')}
            value={String(totals.offline)}
            prefix={<CloseCircleOutlined aria-hidden style={{ color: 'var(--ant-color-error)' }} />}
          />
        </Col>
        <Col xs={12} md={6} lg={4}>
          <Statistic
            title={t('pages.nodes.avgLatency')}
            value={totals.avgLatency > 0 ? `${totals.avgLatency} ms` : '-'}
            prefix={<ThunderboltOutlined aria-hidden />}
          />
        </Col>
        <Col xs={24} sm={12} lg={5}>
          <Statistic
            title={t('clients')}
            value={fleet ? count.format(fleet.clientCount) : '-'}
            prefix={<TeamOutlined aria-hidden />}
            suffix={
              fleet &&
              (fleet.onlineCount > 0 || fleet.onlineComplete === false) && (
                <Tooltip title={onlineLabel}>
                  <span
                    role="img"
                    className="node-summary-online"
                    aria-label={
                      fleet.onlineCount > 0
                        ? count.format(fleet.onlineCount) + ' ' + onlineLabel
                        : onlineLabel
                    }
                  >
                    <span aria-hidden>
                      {fleet.onlineCount > 0 ? count.format(fleet.onlineCount) : '—'}
                    </span>
                  </span>
                </Tooltip>
              )
            }
          />
        </Col>
        <Col xs={24} sm={12} lg={6}>
          <Statistic
            title={t('pages.nodes.networkSpeed')}
            value={0}
            formatter={() => (
              <span dir="ltr">
                <ArrowUpOutlined aria-hidden style={{ color: 'var(--ant-color-primary)' }} />{' '}
                {rate(speed.up)}
                {' / '}
                <ArrowDownOutlined
                  aria-hidden
                  style={{ color: 'var(--ant-color-text-tertiary)' }}
                />{' '}
                {rate(speed.down)}
              </span>
            )}
          />
        </Col>
      </Row>
    </Card>
  );
}

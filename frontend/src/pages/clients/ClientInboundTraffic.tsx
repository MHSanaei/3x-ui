import { useQuery } from '@tanstack/react-query';
import { Popover, Tag, Tooltip } from 'antd';
import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { keys } from '@/api/queryKeys';
import type { ClientInboundUsage } from '@/generated/zod';
import { useDatepicker } from '@/hooks/useDatepicker';
import type { InboundOption } from '@/hooks/useClients';
import { HttpUtil, IntlUtil, SizeFormatter } from '@/utils';

interface ClientInboundTrafficProps {
  id: number;
  email: string;
  inboundsById: Record<number, InboundOption>;
  protocolColors: Record<string, string>;
}

export default function ClientInboundTraffic({
  id,
  email,
  inboundsById,
  protocolColors,
}: ClientInboundTrafficProps) {
  const { t } = useTranslation();
  const { datepicker } = useDatepicker();
  const [overflowOpen, setOverflowOpen] = useState(false);
  const query = useQuery({
    queryKey: keys.clients.inboundTraffic(id, email),
    refetchInterval: 5000,
    queryFn: async ({ signal }) => {
      const response = await HttpUtil.get<ClientInboundUsage[]>(
        `/panel/api/clients/inboundTraffic/${id}`,
        { email },
        { silent: true, signal },
      );
      if (!response?.success || !Array.isArray(response.obj)) {
        throw new Error(response?.msg || 'Failed to load per-inbound traffic');
      }
      return response.obj;
    },
  });
  const [first, ...overflow] = query.data ?? [];
  if (!first && !query.isError) return null;

  const heading = t('pages.clients.inboundTrafficHeading');
  const renderUsage = (row: ClientInboundUsage) => {
    const protocol = (inboundsById[row.inboundId]?.protocol || '').toLowerCase();
    const usage = row.awaitingReset
      ? t('pages.clients.inboundTrafficPending')
      : row.startedAt > 0
        ? SizeFormatter.sizeFormat(row.up + row.down)
        : t('pages.clients.inboundTrafficUnavailable');
    const cells = (
      <>
        <span className="client-inbound-traffic-label">
          <Tag color={protocolColors[protocol] ?? 'default'} className="client-inbound-traffic-tag">
            {row.inboundName || `#${row.inboundId}`}
          </Tag>
          {row.attachment === 'detached' && (
            <span>{t('pages.clients.inboundTrafficDetached')}</span>
          )}
          {row.attachment === 'deleted' && <span>{t('pages.clients.inboundTrafficDeleted')}</span>}
        </span>
        <bdi className="client-inbound-traffic-amount">
          {usage}
          {row.stale && !row.awaitingReset && row.synchronizedAt > 0 && (
            <small>
              {' '}
              ·{' '}
              {t('pages.clients.inboundTrafficSynced', {
                date: IntlUtil.formatDate(row.synchronizedAt, datepicker),
              })}
            </small>
          )}
        </bdi>
      </>
    );
    if (row.awaitingReset || (row.startedAt <= 0 && row.synchronizedAt <= 0)) {
      return <div className="client-inbound-traffic-row">{cells}</div>;
    }
    return (
      <Tooltip
        trigger={['hover', 'focus', 'click']}
        title={
          <>
            {row.startedAt > 0 && (
              <div>
                {t('pages.clients.inboundTrafficSince', {
                  date: IntlUtil.formatDate(row.startedAt, datepicker),
                })}
              </div>
            )}
            {row.synchronizedAt > 0 && (
              <div>
                {t('pages.clients.inboundTrafficSynced', {
                  date: IntlUtil.formatDate(row.synchronizedAt, datepicker),
                })}
              </div>
            )}
          </>
        }
      >
        <button type="button" className="client-inbound-traffic-row">
          {cells}
        </button>
      </Tooltip>
    );
  };

  return (
    <tr className="client-inbound-traffic">
      <td>{heading}</td>
      <td>
        {first && !query.isError ? (
          <div className="client-inbound-traffic-preview">
            {renderUsage(first)}
            {overflow.length > 0 && (
              <Popover
                trigger="click"
                placement="bottomRight"
                open={overflowOpen}
                onOpenChange={setOverflowOpen}
                destroyOnHidden
                content={
                  <ul className="client-inbound-traffic-list" aria-label={heading}>
                    {overflow.map((row) => (
                      <li key={row.inboundId}>{renderUsage(row)}</li>
                    ))}
                  </ul>
                }
              >
                <button
                  type="button"
                  className="client-inbound-traffic-more"
                  aria-expanded={overflowOpen}
                  aria-label={`+${overflow.length} · ${heading}`}
                >
                  <Tag color="default" className="chip-more">
                    +{overflow.length}
                  </Tag>
                </button>
              </Popover>
            )}
          </div>
        ) : (
          <span>{t('pages.clients.inboundTrafficLoadError')}</span>
        )}
      </td>
    </tr>
  );
}

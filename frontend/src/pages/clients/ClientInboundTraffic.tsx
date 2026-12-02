import { useQuery } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { keys } from '@/api/queryKeys';
import { useDatepicker } from '@/hooks/useDatepicker';
import { HttpUtil, IntlUtil, SizeFormatter } from '@/utils';

interface InboundUsage {
  inboundId: number;
  inboundName: string;
  up: number;
  down: number;
  startedAt: number;
  synchronizedAt: number;
  awaitingReset: boolean;
  attachment: 'attached' | 'detached' | 'deleted';
}

export default function ClientInboundTraffic({ email }: { email: string }) {
  const { t } = useTranslation();
  const { datepicker } = useDatepicker();
  const query = useQuery({
    queryKey: keys.clients.inboundTraffic(email),
    refetchInterval: 5000,
    queryFn: async () => {
      const response = await HttpUtil.get<{ inboundTraffic: InboundUsage[] }>(
        '/panel/api/clients/get',
        { email, includeInboundTraffic: 1 },
        { silent: true },
      );
      if (!response?.success || !Array.isArray(response.obj?.inboundTraffic)) {
        throw new Error(response?.msg || 'Failed to load per-inbound traffic');
      }
      return response.obj.inboundTraffic;
    },
  });
  if (!query.data?.length) {
    return query.isError ? <p>{t('pages.clients.inboundTrafficLoadError')}</p> : null;
  }
  return (
    <ul className="client-inbound-traffic">
      {query.data.map((row) => {
        const usage = row.awaitingReset
          ? t('pages.clients.inboundTrafficPending')
          : row.startedAt > 0
            ? SizeFormatter.sizeFormat(row.up + row.down)
            : t('pages.clients.inboundTrafficUnavailable');
        return (
          <li key={row.inboundId}>
            <span>{row.inboundName || `#${row.inboundId}`}</span>
            {row.attachment === 'detached' && (
              <span className="hint">{t('pages.clients.inboundTrafficDetached')}</span>
            )}
            {row.attachment === 'deleted' && (
              <span className="hint">{t('pages.clients.inboundTrafficDeleted')}</span>
            )}
            {' · '}
            {usage}
            {row.startedAt > 0 && !row.awaitingReset && (
              <span className="hint">
                {t('pages.clients.inboundTrafficSince', {
                  date: IntlUtil.formatDate(row.startedAt, datepicker),
                })}
              </span>
            )}
            {row.synchronizedAt > 0 && !row.awaitingReset && (
              <span className="hint">
                {t('pages.clients.inboundTrafficSynced', {
                  date: IntlUtil.formatDate(row.synchronizedAt, datepicker),
                })}
              </span>
            )}
          </li>
        );
      })}
    </ul>
  );
}

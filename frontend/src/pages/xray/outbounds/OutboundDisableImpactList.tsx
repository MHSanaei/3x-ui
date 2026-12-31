import { useTranslation } from 'react-i18next';

import type { OutboundDisableImpact } from '@/lib/xray/outbound-availability';

export default function OutboundDisableImpactList({ impact }: { impact: OutboundDisableImpact }) {
  const { t } = useTranslation();
  const lines = [
    ...impact.rules.map((label) => t('pages.xray.outbound.disableRule', { label })),
    ...(impact.masterRules > 0
      ? [t('pages.xray.outbound.disableMasterRules', { n: impact.masterRules })]
      : []),
    ...impact.balancers.map((tag) => t('pages.xray.outbound.disableBalancer', { tag })),
    ...impact.outbounds.map((tag) => t('pages.xray.outbound.disableChained', { tag })),
    ...(impact.nextDefault
      ? [
          impact.nextDefault.tag
            ? t('pages.xray.outbound.disableDefault', { tag: impact.nextDefault.tag })
            : t('pages.xray.outbound.disableDefaultUntagged', {
                protocol: impact.nextDefault.protocol,
              }),
        ]
      : []),
  ];
  return (
    <div>
      <p style={{ marginBottom: 8 }}>{t('pages.xray.outbound.disableHeader')}</p>
      <ul style={{ margin: 0, paddingInlineStart: 20 }}>
        {lines.map((line, index) => (
          <li key={index}>
            <bdi>{line}</bdi>
          </li>
        ))}
      </ul>
      {impact.rules.length + impact.masterRules > 0 && (
        <p style={{ marginTop: 8, marginBottom: 0 }}>
          {t('pages.xray.outbound.disableFallThrough')}
        </p>
      )}
    </div>
  );
}

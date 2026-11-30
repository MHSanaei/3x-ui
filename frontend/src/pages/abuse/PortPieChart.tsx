import { useLayoutEffect, useRef } from 'react';
import { useTranslation } from 'react-i18next';
import { Empty, theme } from 'antd';
import { init, use as registerECharts, type EChartsType } from 'echarts/core';
import { PieChart, type PieSeriesOption } from 'echarts/charts';
import { TooltipComponent, type TooltipComponentOption } from 'echarts/components';
import { CanvasRenderer } from 'echarts/renderers';

registerECharts([PieChart, TooltipComponent, CanvasRenderer]);

export type DestinationPort = { network: string; port: number; connections: number };

const MAX_SLICES = 6;
const SMALL_SHARE = 0.02;
const COLORS = ['#2363a2', '#187765', '#a64531', '#7152a4', '#8b6119', '#216d8d'];

export default function PortPieChart({ ports }: { ports: DestinationPort[] }) {
  const { t, i18n } = useTranslation();
  const { token } = theme.useToken();
  const chartElement = useRef<HTMLDivElement>(null);
  const chart = useRef<EChartsType | null>(null);
  const locale = i18n.resolvedLanguage;
  const heading = t('pages.abuse.accountPorts');
  const otherLabel = t('pages.abuse.otherPorts');
  const hasPorts = ports.some((port) => port.connections > 0);

  useLayoutEffect(() => {
    if (!hasPorts || !chartElement.current) return;
    const instance = init(chartElement.current);
    chart.current = instance;
    const observer = new ResizeObserver(() => instance.resize());
    observer.observe(chartElement.current);
    return () => {
      observer.disconnect();
      instance.dispose();
      chart.current = null;
    };
  }, [hasPorts]);

  useLayoutEffect(() => {
    if (!chart.current) return;
    const numberFormat = new Intl.NumberFormat(locale);
    const rows = ports
      .filter((port) => port.connections > 0)
      .sort((a, b) => b.connections - a.connections);
    const total = rows.reduce((sum, port) => sum + port.connections, 0);
    const smallCount = rows.filter((port) => port.connections / total < SMALL_SHARE).length;
    const groupSmall = rows.length > MAX_SLICES || smallCount > 1;
    const visibleCount = groupSmall
      ? Math.max(1, Math.min(MAX_SLICES - 1, rows.length - Math.max(2, smallCount)))
      : rows.length;
    const data = rows.slice(0, visibleCount).map((port) => ({
      name: `${port.network.toUpperCase()} ${port.port}`,
      value: port.connections,
    }));
    if (visibleCount < rows.length) {
      data.push({
        name: otherLabel,
        value: rows.slice(visibleCount).reduce((sum, port) => sum + port.connections, 0),
      });
    }

    chart.current.setOption({
      animation: false,
      color: COLORS,
      textStyle: { fontFamily: token.fontFamily },
      tooltip: {
        trigger: 'item',
        confine: true,
        renderMode: 'richText',
        backgroundColor: token.colorBgElevated,
        borderColor: token.colorBorderSecondary,
        textStyle: { color: token.colorText },
      } satisfies TooltipComponentOption,
      series: [
        {
          type: 'pie',
          radius: '64%',
          avoidLabelOverlap: true,
          itemStyle: { borderWidth: 1, borderColor: token.colorBgContainer },
          label: {
            alignTo: 'labelLine',
            bleedMargin: 6,
            color: token.colorText,
            fontSize: 12,
            lineHeight: 16,
            formatter: ({ name, value }) => `${name}\n${numberFormat.format(Number(value))}`,
          },
          labelLine: { length: 10, length2: 10 },
          labelLayout: { hideOverlap: true },
          data: data.map((item) => ({
            ...item,
            label:
              item.value / total >= 0.22
                ? { position: 'inside', color: '#fff' }
                : { position: 'outside' },
          })),
        } satisfies PieSeriesOption,
      ],
    });
  }, [locale, otherLabel, ports, token]);

  if (!hasPorts) return <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} />;

  const numberFormat = new Intl.NumberFormat(locale);
  return (
    <>
      <div ref={chartElement} className="abuse-port-pie" role="img" aria-label={heading} />
      <details className="abuse-port-details" open>
        <summary>{t('pages.abuse.portDetails')}</summary>
        <dl>
          {ports.map(({ network, port, connections }) => (
            <div key={`${network}:${port}`}>
              <dt>
                {network.toUpperCase()} {port}
              </dt>
              <dd>{numberFormat.format(connections)}</dd>
            </div>
          ))}
        </dl>
      </details>
    </>
  );
}

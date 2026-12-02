import { Tag, Tooltip } from 'antd';

import { useSpeedFormatter } from '@/hooks/useSpeedUnit';
import { SPEED_TAG_CLASS_NAME, SPEED_TAG_STYLE } from '@/components/utility/speedTagStyle';

import type { InboundSpeedEntry } from './types';

// True when an inbound has live throughput worth showing.
export function isActiveSpeed(speed?: InboundSpeedEntry): speed is InboundSpeedEntry {
  return !!speed && (speed.up > 0 || speed.down > 0);
}

interface InboundSpeedTagProps {
  speed: InboundSpeedEntry;
  withTooltip?: boolean;
  tableCell?: boolean;
}

// Blue "↑ up / ↓ down" rate tag, optionally with a stacked breakdown tooltip.
export function InboundSpeedTag({
  speed,
  withTooltip = false,
  tableCell = false,
}: InboundSpeedTagProps) {
  const formatSpeed = useSpeedFormatter();
  const tag = (
    <Tag
      color="blue"
      className={tableCell ? SPEED_TAG_CLASS_NAME : undefined}
      style={tableCell ? SPEED_TAG_STYLE : undefined}
    >
      ↑ {formatSpeed(speed.up)}
      {' / '}↓ {formatSpeed(speed.down)}
    </Tag>
  );
  if (!withTooltip) return tag;
  return (
    <Tooltip
      title={
        <div>
          <div>↑ {formatSpeed(speed.up)}</div>
          <div>↓ {formatSpeed(speed.down)}</div>
        </div>
      }
    >
      {tag}
    </Tooltip>
  );
}

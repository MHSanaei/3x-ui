import { useOutboundTraffic } from '@/hooks/useXraySetting';
import { SizeFormatter } from '@/utils';

export default function OutboundTrafficCell({ tag }: { tag?: string }) {
  const { up, down } = useOutboundTraffic(tag);
  return (
    <>
      <span className="traffic-up">↑ {SizeFormatter.sizeFormat(up)}</span>
      <span className="traffic-sep" />
      <span className="traffic-down">↓ {SizeFormatter.sizeFormat(down)}</span>
    </>
  );
}

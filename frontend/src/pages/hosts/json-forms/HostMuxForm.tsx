import { MuxForm } from '@/pages/xray/outbounds/transport';

import OutboundSubtreeJsonForm from './OutboundSubtreeJsonForm';
import { serializeOverride } from './helpers';

// The fields of the sub-JSON mux editor. Switched off, the host stores '' and inherits the global mux,
// unless its stored value switches mux off itself.
const DEFAULT_MUX = {
  enabled: false,
  concurrency: 8,
  xudpConcurrency: 16,
  xudpProxyUDP443: 'reject',
};

export default function HostMuxForm({
  value,
  onChange,
}: {
  value?: string;
  onChange?: (next: string) => void;
}) {
  return (
    <OutboundSubtreeJsonForm
      value={value}
      onChange={onChange}
      path={['mux']}
      defaultSubtree={DEFAULT_MUX}
      serialize={(mux) =>
        (mux as { enabled?: boolean } | undefined)?.enabled ? serializeOverride(mux) : ''
      }
      render={() => <MuxForm />}
    />
  );
}

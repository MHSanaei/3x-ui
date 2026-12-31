import { FinalMaskForm } from '@/lib/xray/forms/transport';
import type { FinalMaskStreamSettings } from '@/schemas/protocols/stream/finalmask';

import FormIsland from './FormIsland';

interface FinalMaskFieldProps {
  value?: FinalMaskStreamSettings;
  onChange?: (next: FinalMaskStreamSettings) => void;
  network: string;
  protocol: string;
  showAll?: boolean;
  side?: 'server' | 'client';
  onKcpMtu?: (mtu: number) => void;
}

const EMPTY: FinalMaskStreamSettings = { tcp: [], udp: [] };

export default function FinalMaskField({ value, onChange, ...target }: FinalMaskFieldProps) {
  return (
    <FormIsland
      name="finalmask"
      value={value ?? EMPTY}
      onChange={onChange}
      reportUpgrades={target.side !== 'server'}
    >
      {(form) => <FinalMaskForm name="finalmask" form={form} {...target} />}
    </FormIsland>
  );
}

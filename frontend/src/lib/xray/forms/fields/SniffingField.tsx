import { useState } from 'react';

import SniffingFields from '@/lib/xray/forms/SniffingFields';
import { SniffingSchema, type Sniffing } from '@/schemas/primitives/sniffing';

import FormIsland from './FormIsland';

interface SniffingFieldProps {
  value?: Sniffing;
  onChange?: (next: Sniffing) => void;
  enableLabel: string;
}

const DEFAULTS = SniffingSchema.parse({});

// The inbound JSON shows disabled sniffing as a bare { enabled: false }, whatever the form holds.
const isBareOff = (value: Sniffing) => !value.enabled && Object.keys(value).length === 1;

export default function SniffingField({ value, onChange, enableLabel }: SniffingFieldProps) {
  // Switching it back on offers the choices made before.
  const [kept, setKept] = useState(value ?? DEFAULTS);
  let shown = value ?? DEFAULTS;
  if (isBareOff(shown)) shown = kept.enabled ? { ...kept, enabled: false } : kept;
  if (shown !== kept) setKept(shown);

  return (
    <FormIsland name="sniffing" value={shown} onChange={onChange} preserve>
      {(form) => <SniffingFields name={['sniffing']} form={form} enableLabel={enableLabel} />}
    </FormIsland>
  );
}

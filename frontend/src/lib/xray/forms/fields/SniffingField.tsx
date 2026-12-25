import SniffingFields from '@/lib/xray/forms/SniffingFields';
import { SniffingSchema, type Sniffing } from '@/schemas/primitives/sniffing';

import FormIsland from './FormIsland';

interface SniffingFieldProps {
  value?: Sniffing;
  onChange?: (next: Sniffing) => void;
  enableLabel: string;
}

const DEFAULTS = SniffingSchema.parse({});

export default function SniffingField({ value, onChange, enableLabel }: SniffingFieldProps) {
  return (
    <FormIsland name="sniffing" value={value ?? DEFAULTS} onChange={onChange} preserve>
      {(form) => <SniffingFields name={['sniffing']} form={form} enableLabel={enableLabel} />}
    </FormIsland>
  );
}

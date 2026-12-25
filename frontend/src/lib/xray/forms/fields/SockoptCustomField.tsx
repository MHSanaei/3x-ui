import { CustomSockoptList } from '@/components/form';
import type { CustomSockopt } from '@/schemas/protocols/stream/sockopt';

import FormIsland from './FormIsland';

interface SockoptCustomFieldProps {
  value?: CustomSockopt[];
  onChange?: (next: CustomSockopt[]) => void;
}

const EMPTY: CustomSockopt[] = [];

export default function SockoptCustomField({ value, onChange }: SockoptCustomFieldProps) {
  return (
    <FormIsland name="customSockopt" value={value ?? EMPTY} onChange={onChange} layout={{}}>
      {() => <CustomSockoptList name={['customSockopt']} />}
    </FormIsland>
  );
}

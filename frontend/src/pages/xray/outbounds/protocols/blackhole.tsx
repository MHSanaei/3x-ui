import { useFormContext, useWatch } from 'react-hook-form';

import ResponseFields from './response-fields';

export default function BlackholeFields() {
  const { control } = useFormContext();
  const type = useWatch({ control, name: 'settings.type' }) as string | undefined;
  return (
    <ResponseFields
      typeName={['settings', 'type']}
      dataName={['settings', 'customResponseData']}
      type={type}
    />
  );
}

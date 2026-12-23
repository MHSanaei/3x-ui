import { useEffect, useRef, type ReactNode } from 'react';
import { Form } from 'antd';
import type { FormInstance, FormProps } from 'antd';

import { useExternalRevision } from '@/hooks/useExternalRevision';

interface FormIslandProps<T> {
  name: string;
  value: T;
  onChange?: (next: T) => void;
  // Also reports keys that no mounted field owns.
  preserve?: boolean;
  // Reports shapes the form upgraded on a reload, for a JSON tab that is not typed in live.
  reportUpgrades?: boolean;
  layout?: Pick<FormProps, 'colon' | 'labelCol' | 'wrapperCol' | 'labelWrap'>;
  children: (form: FormInstance) => ReactNode;
}

const FIELD_LAYOUT: FormIslandProps<unknown>['layout'] = {
  colon: false,
  labelCol: { sm: { span: 8 } },
  wrapperCol: { sm: { span: 14 } },
  labelWrap: true,
};

// An AntD form store behind value/onChange, reloaded whenever the value changes from outside.
export default function FormIsland<T>(props: FormIslandProps<T>) {
  const { value, onChange } = props;
  const { revision, noteEmit } = useExternalRevision(value);
  return (
    <LoadedIsland
      key={revision}
      {...props}
      reloaded={revision > 0}
      onChange={(next) => {
        noteEmit(next);
        onChange?.(next);
      }}
    />
  );
}

function LoadedIsland<T>({
  name,
  value,
  onChange,
  preserve = false,
  reportUpgrades = false,
  layout = FIELD_LAYOUT,
  children,
  reloaded,
}: FormIslandProps<T> & { reloaded: boolean }) {
  const [form] = Form.useForm();
  const onChangeRef = useRef(onChange);
  useEffect(() => {
    onChangeRef.current = onChange;
  });
  const lastEmitted = useRef(JSON.stringify(value));
  // A reload may rewrite legacy shapes; writing that back would edit the JSON someone is typing.
  const settled = useRef<string | null>(null);
  const stored = () => JSON.stringify(form.getFieldsValue(true)[name]);

  const edited = Form.useWatch(name, { form, preserve }) as T | undefined;

  // Children rewrite the store in their mount effects, which run before this one.
  useEffect(() => {
    if (!reloaded) return;
    settled.current = stored();
    if (reportUpgrades && settled.current !== lastEmitted.current) {
      onChangeRef.current?.(form.getFieldsValue(true)[name]);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  useEffect(() => {
    // Fields that mount late change what is watched, not what is stored.
    if (edited === undefined || stored() === settled.current) return;
    settled.current = null;
    const serialized = JSON.stringify(edited);
    if (serialized === lastEmitted.current) return;
    lastEmitted.current = serialized;
    onChangeRef.current?.(edited);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [edited]);

  return (
    <Form form={form} component={false} {...layout} initialValues={{ [name]: value }}>
      {children(form)}
    </Form>
  );
}

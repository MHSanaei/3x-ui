import { useEffect, useEffectEvent, useState, type ReactNode } from 'react';
import { Form } from 'antd';
import { FormProvider, useForm, useWatch } from 'react-hook-form';
import type { FieldValues } from 'react-hook-form';

import { nestAtPath, parseJsonObject, serializeOverride } from './helpers';

interface OutboundSubtreeJsonFormProps {
  value?: string;
  onChange?: (next: string) => void;
  /* Form path the inner form edits, e.g. ['streamSettings', 'sockopt'] or ['mux']. */
  path: (string | number)[];
  /* Renders the reused outbound form, which binds to this wrapper's RHF context. */
  render: () => ReactNode;
  /* Seeds the form when the stored value is empty, so toggling a section on
     pre-fills sensible defaults instead of blanks (used by Mux). */
  defaultSubtree?: Record<string, unknown>;
  /* Turns the edited subtree into the stored JSON string (default: prune empties).
     Mux overrides this to store '' (= inherit) when its enable flag is off. */
  serialize?: (subtree: unknown) => string;
}

/** Runs the outbound transport forms, which bind to fixed paths, in their own RHF form and
 *  reports the edited subtree as JSON. component={false} avoids a nested <form> node. */
export default function OutboundSubtreeJsonForm({
  value = '',
  onChange,
  path,
  render,
  defaultSubtree,
  serialize = serializeOverride,
}: OutboundSubtreeJsonFormProps) {
  const [initial] = useState<Record<string, unknown>>(() => {
    const parsed = parseJsonObject(value);
    return Object.keys(parsed).length ? parsed : (defaultSubtree ?? {});
  });
  const [defaultValues] = useState<FieldValues>(() => {
    const hasInitial = Object.keys(initial).length > 0;
    return nestAtPath(path, hasInitial ? initial : undefined) as FieldValues;
  });
  // What the stored value serializes to: as long as the form says the same, that value stays as it is.
  const [stored] = useState(() =>
    Object.keys(parseJsonObject(value)).length ? { value, serialized: serialize(initial) } : null,
  );
  const methods = useForm<FieldValues>({ defaultValues });
  const reportChange = useEffectEvent((next: string) => onChange?.(next));

  const subtree = useWatch({ control: methods.control, name: path.join('.') });

  useEffect(() => {
    const serialized = serialize(subtree);
    const next = serialized === stored?.serialized ? stored.value : serialized;
    if (next !== value) reportChange(next);
    /* serialize is logically stable; re-run only when the edited subtree changes. */
    /* eslint-disable-next-line react-hooks/exhaustive-deps */
  }, [subtree, value]);

  return (
    <FormProvider {...methods}>
      <Form
        component={false}
        colon={false}
        labelCol={{ sm: { span: 8 } }}
        wrapperCol={{ sm: { span: 14 } }}
        labelWrap
      >
        {render()}
      </Form>
    </FormProvider>
  );
}

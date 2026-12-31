import { useFormContext, useWatch } from 'react-hook-form';

// Rows of a plain string list. useFieldArray takes objects only: it leaves blank strings out
// of its own copy, so its remove() then hits another row than the one on screen.
export function useStringRows(name: string) {
  const { control, getValues, setValue } = useFormContext();
  const stored: unknown = useWatch({ control, name });
  const current = () => {
    const rows: unknown = getValues(name);
    return Array.isArray(rows) ? (rows as string[]) : [];
  };
  return {
    count: Array.isArray(stored) ? stored.length : 0,
    append: () => setValue(name, [...current(), '']),
    remove: (index: number) =>
      setValue(
        name,
        current().filter((_, row) => row !== index),
      ),
  };
}

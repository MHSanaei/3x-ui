import { useQuery } from '@tanstack/react-query';
import { defaultSettingsQuery } from './defaultSettings';

// Only the server's explicit non-secret startup admission is accepted.
// The actual Mesh operation routes independently check the owned runtime.
export function useMeshAdmission() {
  const query = useQuery(defaultSettingsQuery);
  return {
    admitted: query.isSuccess && query.data.tsubasaMeshAdmitted === true,
    loading: query.isPending,
    failed: query.isError,
    refresh: query.refetch,
  };
}

import { useMutation, useQueryClient } from '@tanstack/react-query';

import { HttpUtil } from '@/utils';
import { keys } from '@/api/queryKeys';
import {
  normalizeObservatoryOverride,
  type SubBalancer,
  type SubBalancerFormValues,
} from '@/schemas/subBalancer';

// Weights and the observatory override go as one JSON string each, and every
// key is decided on its own: the server replaces the whole row.
export function toWirePayload(values: SubBalancerFormValues): Record<string, unknown> {
  const { memberWeights, observatory, ...rest } = values;
  const probing = values.strategy === 'leastPing' || values.strategy === 'leastLoad';
  const override = probing ? normalizeObservatoryOverride(observatory) : undefined;
  return {
    ...rest,
    ...(override ? { observatory: JSON.stringify(override) } : {}),
    ...(values.strategy === 'leastLoad' && memberWeights && Object.keys(memberWeights).length > 0
      ? { memberWeights: JSON.stringify(memberWeights) }
      : {}),
  };
}

// Toggling goes through the same full-row update as the form: whatever it
// leaves out is cleared on the server.
export function togglePayload(balancer: SubBalancer): SubBalancerFormValues {
  return {
    remark: balancer.remark,
    strategy: balancer.strategy,
    inboundIds: balancer.inboundIds,
    memberWeights: balancer.memberWeights ?? undefined,
    observatory: normalizeObservatoryOverride(balancer.observatory),
    sortOrder: balancer.sortOrder,
    enabled: !balancer.enabled,
  };
}

export function useSubBalancerMutations() {
  const queryClient = useQueryClient();
  const invalidate = () => queryClient.invalidateQueries({ queryKey: keys.subBalancers.root() });

  const createMut = useMutation({
    mutationFn: (payload: SubBalancerFormValues) =>
      HttpUtil.post('/panel/api/sub-balancers', toWirePayload(payload)),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  const updateMut = useMutation({
    mutationFn: ({ id, payload }: { id: number; payload: SubBalancerFormValues }) =>
      HttpUtil.post(`/panel/api/sub-balancers/${id}`, toWirePayload(payload)),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  const removeMut = useMutation({
    mutationFn: (id: number) => HttpUtil.post(`/panel/api/sub-balancers/${id}/del`),
    onSuccess: (msg) => {
      if (msg?.success) invalidate();
    },
  });

  return {
    create: (payload: SubBalancerFormValues) => createMut.mutateAsync(payload),
    update: (id: number, payload: SubBalancerFormValues) => updateMut.mutateAsync({ id, payload }),
    remove: (id: number) => removeMut.mutateAsync(id),
  };
}

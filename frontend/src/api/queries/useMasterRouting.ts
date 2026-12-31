import { useMemo } from 'react';
import { useQuery } from '@tanstack/react-query';
import { z } from 'zod';

import { keys } from '@/api/queryKeys';
import { MasterRoutingSchema } from '@/generated/zod';
import type { RuleObject } from '@/schemas/routing';
import { HttpUtil } from '@/utils';

export interface MasterRules {
  masterGuid: string;
  rules: RuleObject[];
}

async function fetchMasterRouting(): Promise<MasterRules[]> {
  const msg = await HttpUtil.get('/panel/api/xray/masterRouting', undefined, { silent: true });
  if (!msg.success) throw new Error(msg.msg || 'request failed');
  if (msg.obj == null) return [];
  return z
    .array(MasterRoutingSchema)
    .parse(msg.obj)
    .map((row) => ({ masterGuid: row.masterGuid, rules: JSON.parse(row.rules) as RuleObject[] }));
}

export function useMasterRouting() {
  return useQuery({ queryKey: keys.xray.masterRouting(), queryFn: fetchMasterRouting });
}

/** The rules of every master panel in one list. */
export function useMasterRules(): RuleObject[] {
  const { data } = useMasterRouting();
  return useMemo(() => (data ?? []).flatMap((master) => master.rules), [data]);
}

import type { NodeRecord } from '@/api/queries/useNodesQuery';
import type { HostRecord } from '@/schemas/api/host';
import type { InboundSummaryCounts } from '@/generated/types';

export interface StreamHints {
  network: string;
  isTls: boolean;
  isReality: boolean;
}

export type ProtocolFlags = {
  isVMess?: boolean;
  isVLess?: boolean;
  isTrojan?: boolean;
  isSS?: boolean;
  isHysteria?: boolean;
  isMixed?: boolean;
  isHTTP?: boolean;
  isWireguard?: boolean;
  isAmneziawg?: boolean;
  isTuic?: boolean;
  isTunnel?: boolean;
};

export interface DBInboundRecord extends ProtocolFlags {
  id: number;
  enable: boolean;
  remark: string;
  subSortIndex: number;
  port: number;
  protocol: string;
  up: number;
  down: number;
  total: number;
  expiryTime: number;
  _expiryTime: { valueOf(): number } | null;
  nodeId?: number | null;
  settings: unknown;
  streamSettings: unknown;
}

export interface ClientCountEntry {
  clients: number;
  active: string[];
  deactive: string[];
  depleted: string[];
  expiring: string[];
  online: string[];
  onlineAttribution?: 'pending' | 'unavailable' | 'inbound' | 'node' | 'unsupported';
  summary?: InboundSummaryCounts;
  onlineTotal?: number | null;
}

export type ClientBadgeCategory = 'active' | 'deactive' | 'depleted' | 'online';
export type LoadClientBadge = (
  id: number,
  category: ClientBadgeCategory,
  signal: AbortSignal,
) => Promise<string[]>;

export interface InboundSpeedEntry {
  up: number;
  down: number;
}

export type RowAction =
  | 'move'
  | 'edit'
  | 'showInfo'
  | 'export'
  | 'subs'
  | 'clipboard'
  | 'delete'
  | 'resetTraffic'
  | 'delAllClients'
  | 'clone';

export type GeneralAction = 'import' | 'export' | 'subs' | 'resetInbounds';

export interface InboundListProps {
  dbInbounds: DBInboundRecord[];
  clientCount: Record<number, ClientCountEntry>;
  clientCountsPending: boolean;
  loadClientBadge?: LoadClientBadge;
  onlineClients: string[];
  lastOnlineMap: Record<string, number>;
  inboundSpeed: Record<number, InboundSpeedEntry>;
  expireDiff: number;
  trafficDiff: number;
  pageSize: number;
  isMobile: boolean;
  subEnable: boolean;
  nodesById: Map<number, NodeRecord>;
  hasActiveNode: boolean;
  hosts: HostRecord[];
  onAddInbound: () => void;
  onGeneralAction: (key: GeneralAction) => void;
  onRowAction: (action: { key: RowAction; dbInbound: DBInboundRecord }) => void;
  onBulkDelete: (ids: number[]) => Promise<boolean>;
}

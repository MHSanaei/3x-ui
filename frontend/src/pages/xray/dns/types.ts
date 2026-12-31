import type { DnsObject } from '@/schemas/dns';
import type { DnsServerValue } from './DnsServerModal';

// Omit would fold the named keys into DnsObject's index signature.
export type DnsConfig = {
  [K in keyof DnsObject as string extends K ? never : K]: K extends 'servers'
    ? DnsServerValue[] | undefined
    : DnsObject[K];
};

export interface HostRow {
  domain: string;
  values: string[];
}

export interface FakednsRow {
  ipPool: string;
  poolSize: number;
}

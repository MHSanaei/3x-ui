import type { TFunction } from 'i18next';

import type { ClientCountEntry } from './types';

export function onlineStatusLabel(entry: ClientCountEntry, t: TFunction) {
  switch (entry.onlineAttribution) {
    case 'pending':
      return t('loading');
    case 'inbound':
      return '0';
    case 'node':
      return `0 (${t('pages.inbounds.node')})`;
    case 'unsupported':
      return `${t('pages.nodes.statusValues.unknown')} (${t('pages.inbounds.node')})`;
    default:
      return t('pages.nodes.statusValues.unknown');
  }
}

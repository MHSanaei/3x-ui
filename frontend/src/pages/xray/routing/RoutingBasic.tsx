import { useCallback, useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import { Alert, Select, Switch } from 'antd';

import { selectTagRender } from '@/components/form';
import { SettingListItem } from '@/components/ui';
import {
  effectiveDefaultOutbound,
  resolveOutboundAvailability,
  type ExternalOutbounds,
} from '@/lib/xray/outbound-availability';
import { outboundTagOptions } from '@/lib/xray/outbound-tag-options';
import type { AdGuardStats } from '@/schemas/xray';
import type { XraySettingsValue, SetTemplate } from '@/hooks/useXraySetting';
import {
  BITTORRENT_PROTOCOLS,
  BLOCK_DOMAINS_OPTIONS,
  DOMAINS_OPTIONS,
  IPS_OPTIONS,
  SERVICES_OPTIONS,
  blockedSettings,
  directSettings,
  ipv4Settings,
} from '../basics/constants';
import { ruleGetter, ruleSetter, setDefaultOutboundTag, syncOutbound } from '../basics/helpers';

interface RoutingBasicProps {
  templateSettings: XraySettingsValue | null;
  setTemplateSettings: SetTemplate;
  adGuardStats?: AdGuardStats;
  externalOutbounds?: ExternalOutbounds;
}

export default function RoutingBasic({
  templateSettings,
  setTemplateSettings,
  adGuardStats,
  externalOutbounds,
}: RoutingBasicProps) {
  const { t, i18n } = useTranslation();

  const mutate = useCallback(
    (mutator: (next: XraySettingsValue) => void) => {
      setTemplateSettings((prev) => {
        if (!prev) return prev;
        const clone = JSON.parse(JSON.stringify(prev)) as XraySettingsValue;
        mutator(clone);
        return clone;
      });
    },
    [setTemplateSettings],
  );

  const blockedIPs = ruleGetter(templateSettings, 'blocked', 'ip');
  const blockedDomains = ruleGetter(templateSettings, 'blocked', 'domain');
  const blockedProtocols = ruleGetter(templateSettings, 'blocked', 'protocol');
  const directIPs = ruleGetter(templateSettings, 'direct', 'ip');
  const directDomains = ruleGetter(templateSettings, 'direct', 'domain');
  const ipv4Domains = ruleGetter(templateSettings, 'IPv4', 'domain');

  const torrentActive = BITTORRENT_PROTOCOLS.every((p) => blockedProtocols.includes(p));
  const lost = useMemo(
    () => resolveOutboundAvailability(templateSettings, externalOutbounds).outbounds,
    [templateSettings, externalOutbounds],
  );
  const defaultOutbound = useMemo(
    () => effectiveDefaultOutbound(templateSettings, externalOutbounds),
    [templateSettings, externalOutbounds],
  );
  const defaultOutboundOptions = useMemo(() => {
    const tags = new Set<string>(['direct', 'blocked']);
    for (const o of templateSettings?.outbounds ?? []) {
      if (o?.tag) tags.add(o.tag);
    }
    const options = outboundTagOptions([...tags], new Set(lost.keys()), t('disabled'));
    if (!defaultOutbound || defaultOutbound.tag) return options;
    const label = t('pages.xray.untaggedOutbound', { protocol: defaultOutbound.protocol });
    return [{ value: '', label, disabled: true }, ...options];
  }, [templateSettings, defaultOutbound, lost, t]);

  // The core skips every rule of a lost outbound, so its lists must not read as active.
  const lostNote = (tag: string) =>
    lost.has(tag) ? t('pages.xray.rules.targetUnavailable', { tag }) : undefined;

  return (
    <>
      <Alert
        type="warning"
        showIcon
        className="mb-12 hint-alert"
        title={t('pages.xray.blockConnectionsConfigsDesc')}
      />

      <SettingListItem
        title={t('pages.xray.defaultOutbound')}
        description={t(
          defaultOutbound?.subscribed
            ? 'pages.xray.defaultOutboundSubscribed'
            : 'pages.xray.defaultOutboundDesc',
        )}
        paddings="small"
        control={
          <Select
            value={defaultOutbound?.tag}
            disabled={defaultOutbound?.subscribed}
            style={{ width: '100%' }}
            options={defaultOutboundOptions}
            onChange={(tag) => mutate((tt) => setDefaultOutboundTag(tt, tag))}
          />
        }
      />

      <SettingListItem
        title={t('pages.xray.Torrent')}
        description={lostNote('blocked')}
        paddings="small"
        control={
          <Switch
            checked={torrentActive && !lost.has('blocked')}
            disabled={lost.has('blocked')}
            onChange={(checked) =>
              mutate((tt) => {
                const next = checked
                  ? [...blockedProtocols, ...BITTORRENT_PROTOCOLS]
                  : blockedProtocols.filter((d) => !BITTORRENT_PROTOCOLS.includes(d));
                ruleSetter(tt, 'blocked', 'protocol', next);
              })
            }
          />
        }
      />

      <SettingListItem
        title={t('pages.xray.blockips')}
        description={lostNote('blocked')}
        paddings="small"
        control={
          <Select
            mode="tags"
            tagRender={selectTagRender}
            value={blockedIPs}
            disabled={lost.has('blocked')}
            style={{ width: '100%' }}
            options={IPS_OPTIONS}
            onChange={(v) => mutate((tt) => ruleSetter(tt, 'blocked', 'ip', v))}
          />
        }
      />

      <SettingListItem
        title={t('pages.xray.blockdomains')}
        description={lostNote('blocked')}
        paddings="small"
        control={
          <Select
            mode="tags"
            tagRender={selectTagRender}
            value={blockedDomains}
            disabled={lost.has('blocked')}
            style={{ width: '100%' }}
            options={BLOCK_DOMAINS_OPTIONS}
            onChange={(v) => mutate((tt) => ruleSetter(tt, 'blocked', 'domain', v))}
          />
        }
      />

      <SettingListItem
        title={t('pages.xray.adGuardLists')}
        description={
          lostNote('blocked') ?? (
            <>
              {t('pages.xray.adGuardListsDesc')}
              {templateSettings?.adGuardLists?.map((url, index) => {
                const stats = adGuardStats?.[url];
                if (!stats) return null;
                return (
                  <div key={`${url}-${index}`}>
                    {t('pages.xray.adGuardStats', {
                      index: index + 1,
                      accepted: stats.accepted.toLocaleString(i18n.language),
                      skipped: stats.skipped.toLocaleString(i18n.language),
                      active: stats.active.toLocaleString(i18n.language),
                    })}
                  </div>
                );
              })}
            </>
          )
        }
        paddings="small"
        control={
          <Select
            mode="tags"
            tagRender={selectTagRender}
            value={templateSettings?.adGuardLists ?? []}
            disabled={lost.has('blocked')}
            tokenSeparators={['\n', '\r']}
            maxCount={8}
            placeholder="https://example.org/filter.txt"
            style={{ width: '100%' }}
            onChange={(urls) =>
              mutate((tt) => {
                if (!urls.length) {
                  delete tt.adGuardLists;
                  return;
                }
                tt.adGuardLists = urls.map((url) => url.trim());
                if (tt.outbounds?.length && !tt.outbounds.some((o) => o.tag === 'blocked')) {
                  tt.outbounds.push({ ...blockedSettings });
                }
              })
            }
          />
        }
      />

      <Alert
        type="warning"
        showIcon
        className="mb-12 hint-alert"
        title={t('pages.xray.directConnectionsConfigsDesc')}
      />

      <SettingListItem
        title={t('pages.xray.directips')}
        description={lostNote('direct')}
        paddings="small"
        control={
          <Select
            mode="tags"
            tagRender={selectTagRender}
            value={directIPs}
            disabled={lost.has('direct')}
            style={{ width: '100%' }}
            options={IPS_OPTIONS}
            onChange={(v) =>
              mutate((tt) => {
                ruleSetter(tt, 'direct', 'ip', v);
                syncOutbound(tt, 'direct', directSettings, externalOutbounds);
              })
            }
          />
        }
      />

      <SettingListItem
        title={t('pages.xray.directdomains')}
        description={lostNote('direct')}
        paddings="small"
        control={
          <Select
            mode="tags"
            tagRender={selectTagRender}
            value={directDomains}
            disabled={lost.has('direct')}
            style={{ width: '100%' }}
            options={DOMAINS_OPTIONS}
            onChange={(v) =>
              mutate((tt) => {
                ruleSetter(tt, 'direct', 'domain', v);
                syncOutbound(tt, 'direct', directSettings, externalOutbounds);
              })
            }
          />
        }
      />

      <SettingListItem
        title={t('pages.xray.ipv4Routing')}
        description={lostNote('IPv4') ?? t('pages.xray.ipv4RoutingDesc')}
        paddings="small"
        control={
          <Select
            mode="tags"
            tagRender={selectTagRender}
            value={ipv4Domains}
            disabled={lost.has('IPv4')}
            style={{ width: '100%' }}
            options={SERVICES_OPTIONS}
            onChange={(v) =>
              mutate((tt) => {
                ruleSetter(tt, 'IPv4', 'domain', v);
                syncOutbound(tt, 'IPv4', ipv4Settings, externalOutbounds);
              })
            }
          />
        }
      />
    </>
  );
}

import { useEffect, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Input, InputNumber, Select, Switch, Tabs, Tag } from 'antd';
import {
  ApartmentOutlined,
  BellOutlined,
  ClockCircleOutlined,
  GlobalOutlined,
  SafetyCertificateOutlined,
  SettingOutlined,
} from '@ant-design/icons';
import { selectTagRender } from '@/components/form';
import type { AllSetting } from '@/models/setting';
import {
  externalOutboundsOf,
  isPinnableOutbound,
  resolveOutboundAvailability,
} from '@/lib/xray/outbound-availability';
import type { XrayConfigPayload, XraySettingsValue } from '@/schemas/xray';
import { isOutboundProtocol } from '@/schemas/primitives';
import type { InboundListOrder } from '@/schemas/setting';
import { HttpUtil, LanguageManager } from '@/utils';
import { onNumber } from '@/utils/onNumber';
import { DefaultSettingTag, SettingListItem } from '@/components/ui';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import { catTabLabel } from './catTabLabel';
import { sanitizePath } from './uriPath';
import SecretInput from './SecretInput';
import NetworkTrafficSettings from './NetworkTrafficSettings';

interface ApiMsg<T = unknown> {
  success?: boolean;
  obj?: T;
}

const maintenanceStatusColors: Record<string, string> = {
  ready: 'green',
  last_run_successful: 'green',
  running: 'blue',
  skipped: 'orange',
  recovery_required: 'red',
  not_configured: 'orange',
  unsupported: 'default',
  disabled: 'default',
};

interface GeneralTabProps {
  allSetting: AllSetting;
  updateSetting: (patch: Partial<AllSetting>) => void;
}

export default function GeneralTab({ allSetting, updateSetting }: GeneralTabProps) {
  const { t } = useTranslation();
  const { isMobile } = useMediaQuery();

  const [lang, setLang] = useState<string>(() => LanguageManager.getLanguage());
  const [inboundOptions, setInboundOptions] = useState<{ label: string; value: string }[]>([]);
  const [outboundTagList, setOutboundTagList] = useState<string[]>([]);
  const [balancerTagList, setBalancerTagList] = useState<string[]>([]);

  useEffect(() => {
    let cancelled = false;
    (async () => {
      // /options is the slim picker-shaped endpoint — it skips the heavy
      // per-client settings and clientStats payloads that /list ships.
      const msg = (await HttpUtil.get('/panel/api/inbounds/options')) as ApiMsg<
        {
          tag: string;
          protocol: string;
          port: number;
        }[]
      >;
      if (cancelled) return;
      if (msg?.success && Array.isArray(msg.obj)) {
        setInboundOptions(
          msg.obj.map((ib) => ({
            label: `${ib.tag} (${ib.protocol}@${ib.port})`,
            value: ib.tag,
          })),
        );
      } else {
        setInboundOptions([]);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, []);

  useEffect(() => {
    let cancelled = false;
    (async () => {
      // Candidates for the panel egress picker: template outbounds plus
      // subscription-derived outbounds, and routing balancers. The panel egress
      // is injected as a routing rule, so a balancer tag is a valid target
      // (it load-balances the panel's own traffic). The geodata picker, by
      // contrast, dials a forced tag and can only use a concrete outbound.
      const msg = (await HttpUtil.post('/panel/api/xray/', undefined, {
        silent: true,
      })) as ApiMsg<string>;
      if (cancelled || !msg?.success || typeof msg.obj !== 'string') return;
      try {
        const payload = JSON.parse(msg.obj) as Record<string, unknown>;
        const template = (payload.xraySetting || {}) as Record<string, unknown>;
        const lost = resolveOutboundAvailability(
          template as XraySettingsValue,
          externalOutboundsOf(payload as Partial<XrayConfigPayload>),
        );
        const tags = new Set<string>();
        const outbounds = Array.isArray(template.outbounds) ? template.outbounds : [];
        for (const o of outbounds) {
          if (!o || typeof o !== 'object') continue;
          const rec = o as Record<string, unknown>;
          if (isOutboundProtocol(rec, 'blackhole')) continue; // never a useful egress
          const tag = rec.tag;
          if (typeof tag === 'string' && tag && isPinnableOutbound(tag, lost)) tags.add(tag);
        }
        const subTags = Array.isArray(payload.subscriptionOutboundTags)
          ? payload.subscriptionOutboundTags
          : [];
        for (const tag of subTags) {
          if (typeof tag === 'string' && tag && isPinnableOutbound(tag, lost)) tags.add(tag);
        }
        const balancerTags: string[] = [];
        const routing = (template.routing || {}) as Record<string, unknown>;
        const balancers = Array.isArray(routing.balancers) ? routing.balancers : [];
        for (const b of balancers) {
          if (!b || typeof b !== 'object') continue;
          const tag = (b as Record<string, unknown>).tag;
          if (typeof tag !== 'string' || !tag || tags.has(tag)) continue;
          if (!lost.balancers.has(tag)) balancerTags.push(tag);
        }
        setOutboundTagList([...tags]);
        setBalancerTagList(balancerTags);
      } catch {
        setOutboundTagList([]);
        setBalancerTagList([]);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, []);

  // Outbound tags and balancer tags share one picker. When balancers exist they
  // get their own labeled group so it's clear the selection routes through a
  // balancer rather than a single outbound.
  const outboundOptions = useMemo<
    (
      | { label: string; value: string }
      | { label: string; options: { label: string; value: string }[] }
    )[]
  >(() => {
    const outOpts = outboundTagList.map((tag) => ({ label: tag, value: tag }));
    if (balancerTagList.length === 0) return outOpts;
    return [
      { label: t('pages.xray.Outbounds'), options: outOpts },
      {
        label: t('pages.xray.Balancers'),
        options: balancerTagList.map((tag) => ({ label: tag, value: tag })),
      },
    ];
  }, [outboundTagList, balancerTagList, t]);

  const ldapInboundTagList = useMemo(() => {
    const csv = allSetting.ldapInboundTags || '';
    return csv.length
      ? csv
          .split(',')
          .map((s) => s.trim())
          .filter(Boolean)
      : [];
  }, [allSetting.ldapInboundTags]);

  function setLdapInboundTagList(list: string[]) {
    updateSetting({ ldapInboundTags: Array.isArray(list) ? list.join(',') : '' });
  }

  function onLangChange(value: string) {
    setLang(value);
    LanguageManager.setLanguage(value);
  }

  const langOptions = useMemo(
    () =>
      LanguageManager.supportedLanguages.map(
        (l: { value: string; name: string; icon: string }) => ({
          value: l.value,
          label: (
            <>
              <span role="img" aria-label={l.name}>
                {l.icon}
              </span>
              &nbsp;&nbsp;<span>{l.name}</span>
            </>
          ),
        }),
      ),
    [],
  );

  return (
    <Tabs
      defaultActiveKey="1"
      items={[
        {
          key: '1',
          label: catTabLabel(
            <SettingOutlined aria-hidden />,
            t('pages.settings.panelSettings'),
            isMobile,
          ),
          children: (
            <>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.panelListeningIP')}
                description={t('pages.settings.panelListeningIPDesc')}
              >
                <Input
                  value={allSetting.webListen}
                  onChange={(e) => updateSetting({ webListen: e.target.value })}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.panelListeningDomain')}
                description={t('pages.settings.panelListeningDomainDesc')}
              >
                <Input
                  value={allSetting.webDomain}
                  onChange={(e) => updateSetting({ webDomain: e.target.value })}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.panelPort')}
                badge={<DefaultSettingTag settingKey="webPort" value={allSetting.webPort} />}
                description={t('pages.settings.panelPortDesc')}
              >
                <InputNumber
                  value={allSetting.webPort}
                  min={1}
                  max={65535}
                  style={{ width: '100%' }}
                  onChange={onNumber((v) => updateSetting({ webPort: v }))}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.panelUrlPath')}
                description={t('pages.settings.panelUrlPathDesc')}
              >
                <Input
                  value={allSetting.webBasePath}
                  onChange={(e) => updateSetting({ webBasePath: sanitizePath(e.target.value) })}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.sessionMaxAge')}
                badge={
                  <DefaultSettingTag settingKey="sessionMaxAge" value={allSetting.sessionMaxAge} />
                }
                description={t('pages.settings.sessionMaxAgeDesc')}
              >
                <InputNumber
                  value={allSetting.sessionMaxAge}
                  min={60}
                  max={525600}
                  style={{ width: '100%' }}
                  onChange={onNumber((v) => updateSetting({ sessionMaxAge: v }))}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.publicIpRefresh')}
                badge={
                  <DefaultSettingTag
                    settingKey="publicIpRefreshMinutes"
                    value={allSetting.publicIpRefreshMinutes}
                  />
                }
                description={t('pages.settings.publicIpRefreshDesc')}
              >
                <InputNumber
                  value={allSetting.publicIpRefreshMinutes}
                  min={0}
                  max={10080}
                  style={{ width: '100%' }}
                  onChange={onNumber((v) => updateSetting({ publicIpRefreshMinutes: v }))}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.publicIpv6Detect')}
                badge={
                  <DefaultSettingTag
                    settingKey="publicIpv6Detect"
                    value={allSetting.publicIpv6Detect}
                  />
                }
                description={t('pages.settings.publicIpv6DetectDesc')}
              >
                <Switch
                  checked={allSetting.publicIpv6Detect}
                  onChange={(v) => updateSetting({ publicIpv6Detect: v })}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.publicIpv4Override')}
                description={t('pages.settings.publicIpOverrideDesc')}
              >
                <Input
                  value={allSetting.publicIpv4Override}
                  onChange={(e) => updateSetting({ publicIpv4Override: e.target.value.trim() })}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.publicIpv6Override')}
                description={t('pages.settings.publicIpOverrideDesc')}
              >
                <Input
                  value={allSetting.publicIpv6Override}
                  onChange={(e) => updateSetting({ publicIpv6Override: e.target.value.trim() })}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.trustedProxyCidrs')}
                description={t('pages.settings.trustedProxyCidrsDesc')}
              >
                <Input
                  value={allSetting.trustedProxyCIDRs}
                  placeholder="127.0.0.1/32,::1/128"
                  onChange={(e) => updateSetting({ trustedProxyCIDRs: e.target.value })}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.realityScanCandidates')}
                description={t('pages.settings.realityScanCandidatesDesc')}
                badge={
                  <DefaultSettingTag
                    settingKey="realityScanCandidates"
                    value={allSetting.realityScanCandidates}
                  />
                }
              >
                <Input.TextArea
                  rows={3}
                  value={allSetting.realityScanCandidates}
                  placeholder="www.cloudflare.com:443,www.microsoft.com:443"
                  onChange={(e) => updateSetting({ realityScanCandidates: e.target.value })}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.ipLimitAllowlist')}
                description={t('pages.settings.ipLimitAllowlistDesc')}
              >
                <Input
                  value={allSetting.ipLimitAllowlist}
                  placeholder="203.0.113.10,198.51.100.0/24"
                  onChange={(e) => updateSetting({ ipLimitAllowlist: e.target.value })}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.panelOutbound')}
                description={t('pages.settings.panelOutboundDesc')}
              >
                <Select
                  style={{ width: '100%' }}
                  allowClear
                  showSearch
                  value={allSetting.panelOutbound || undefined}
                  placeholder={t('pages.settings.panelOutboundPh')}
                  options={outboundOptions}
                  onChange={(v) =>
                    updateSetting({ panelOutbound: (v as string | undefined) || '' })
                  }
                />
              </SettingListItem>

              <NetworkTrafficSettings allSetting={allSetting} updateSetting={updateSetting} />

              <SettingListItem
                paddings="small"
                title={t('pages.settings.pageSize')}
                badge={<DefaultSettingTag settingKey="pageSize" value={allSetting.pageSize} />}
                description={t('pages.settings.pageSizeDesc')}
              >
                <InputNumber
                  value={allSetting.pageSize}
                  min={0}
                  max={1000}
                  step={5}
                  style={{ width: '100%' }}
                  onChange={onNumber((v) => updateSetting({ pageSize: v }))}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.restartXrayOnClientDisable')}
                description={t('pages.settings.restartXrayOnClientDisableDesc')}
              >
                <Switch
                  checked={allSetting.restartXrayOnClientDisable}
                  onChange={(v) => updateSetting({ restartXrayOnClientDisable: v })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.restartXrayOnClientDepleted')}
              >
                <Switch
                  aria-label={t('pages.settings.restartXrayOnClientDepleted')}
                  checked={allSetting.restartXrayOnClientDepleted}
                  onChange={(v) => updateSetting({ restartXrayOnClientDepleted: v })}
                />
              </SettingListItem>
              <SettingListItem paddings="small" title={t('pages.settings.nodeTrafficFetchTimeout')}>
                <InputNumber
                  min={1}
                  max={30}
                  precision={0}
                  style={{ width: '100%' }}
                  aria-label={t('pages.settings.nodeTrafficFetchTimeout')}
                  value={allSetting.nodeTrafficFetchTimeout}
                  onChange={onNumber((v) => updateSetting({ nodeTrafficFetchTimeout: v }))}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.postgresMaintenance.title')}
                description={
                  allSetting.postgresAutoMaintenanceStatus === 'not_configured' ||
                  (allSetting.postgresAutoMaintenanceEnabled &&
                    allSetting.postgresAutoMaintenanceStatus === 'disabled')
                    ? `${t('pages.settings.postgresMaintenance.descriptionText')} ${t('pages.settings.postgresMaintenance.setupHint')}`
                    : t('pages.settings.postgresMaintenance.descriptionText')
                }
                badge={
                  <Tag
                    color={
                      maintenanceStatusColors[allSetting.postgresAutoMaintenanceStatus] || 'default'
                    }
                  >
                    {t(
                      `pages.settings.postgresMaintenance.status.${allSetting.postgresAutoMaintenanceStatus}`,
                      {
                        defaultValue: allSetting.postgresAutoMaintenanceStatus,
                      },
                    )}
                  </Tag>
                }
              >
                <Switch
                  checked={allSetting.postgresAutoMaintenanceEnabled}
                  aria-label={t('pages.settings.postgresMaintenance.title')}
                  onChange={(v) => updateSetting({ postgresAutoMaintenanceEnabled: v })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.postgresMaintenance.time')}
                description={t('pages.settings.postgresMaintenance.timeDesc')}
              >
                <Input
                  type="time"
                  step={60}
                  value={allSetting.postgresAutoMaintenanceTime}
                  disabled={!allSetting.postgresAutoMaintenanceEnabled}
                  aria-label={t('pages.settings.postgresMaintenance.time')}
                  onChange={(e) => updateSetting({ postgresAutoMaintenanceTime: e.target.value })}
                />
              </SettingListItem>

              <SettingListItem
                paddings="small"
                title={t('pages.settings.inboundListOrder')}
                badge={
                  <DefaultSettingTag
                    settingKey="inboundListOrder"
                    value={allSetting.inboundListOrder}
                  />
                }
                description={t('pages.settings.inboundListOrderDesc')}
              >
                <Select
                  style={{ width: '100%' }}
                  value={allSetting.inboundListOrder || 'id'}
                  onChange={(v) =>
                    updateSetting({ inboundListOrder: (v as InboundListOrder) || 'id' })
                  }
                  options={[
                    { value: 'id', label: t('pages.settings.inboundListOrderOptionId') },
                    { value: 'remark', label: t('pages.settings.inboundListOrderOptionRemark') },
                    { value: 'port', label: t('pages.settings.inboundListOrderOptionPort') },
                    {
                      value: 'protocol',
                      label: t('pages.settings.inboundListOrderOptionProtocol'),
                    },
                    {
                      value: 'subSortIndex',
                      label: t('pages.settings.inboundListOrderOptionSubSortIndex'),
                    },
                  ]}
                />
              </SettingListItem>

              <SettingListItem paddings="small" title={t('pages.settings.language')}>
                <Select
                  value={lang}
                  onChange={onLangChange}
                  style={{ width: '100%' }}
                  options={langOptions}
                />
              </SettingListItem>
            </>
          ),
        },
        {
          key: '2',
          label: catTabLabel(
            <BellOutlined aria-hidden />,
            t('pages.settings.notifications'),
            isMobile,
          ),
          children: (
            <>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.expireTimeDiff')}
                badge={<DefaultSettingTag settingKey="expireDiff" value={allSetting.expireDiff} />}
                description={t('pages.settings.expireTimeDiffDesc')}
              >
                <InputNumber
                  value={allSetting.expireDiff}
                  min={0}
                  style={{ width: '100%' }}
                  onChange={onNumber((v) => updateSetting({ expireDiff: v }))}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.trafficDiff')}
                badge={
                  <DefaultSettingTag settingKey="trafficDiff" value={allSetting.trafficDiff} />
                }
                description={t('pages.settings.trafficDiffDesc')}
              >
                <InputNumber
                  value={allSetting.trafficDiff}
                  min={0}
                  max={100}
                  style={{ width: '100%' }}
                  onChange={onNumber((v) => updateSetting({ trafficDiff: v }))}
                />
              </SettingListItem>
            </>
          ),
        },
        {
          key: '3',
          label: catTabLabel(
            <SafetyCertificateOutlined aria-hidden />,
            t('pages.settings.certs'),
            isMobile,
          ),
          children: (
            <>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.publicKeyPath')}
                description={t('pages.settings.publicKeyPathDesc')}
              >
                <Input
                  value={allSetting.webCertFile}
                  onChange={(e) => updateSetting({ webCertFile: e.target.value })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.privateKeyPath')}
                description={t('pages.settings.privateKeyPathDesc')}
              >
                <Input
                  value={allSetting.webKeyFile}
                  onChange={(e) => updateSetting({ webKeyFile: e.target.value })}
                />
              </SettingListItem>
            </>
          ),
        },
        {
          key: '4',
          label: catTabLabel(
            <GlobalOutlined aria-hidden />,
            t('pages.settings.externalTraffic'),
            isMobile,
          ),
          children: (
            <>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.externalTrafficInformEnable')}
                description={t('pages.settings.externalTrafficInformEnableDesc')}
              >
                <Switch
                  checked={allSetting.externalTrafficInformEnable}
                  onChange={(v) => updateSetting({ externalTrafficInformEnable: v })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.externalTrafficInformURI')}
                description={t('pages.settings.externalTrafficInformURIDesc')}
              >
                <Input
                  value={allSetting.externalTrafficInformURI}
                  placeholder="(http|https)://domain[:port]/path/"
                  onChange={(e) => updateSetting({ externalTrafficInformURI: e.target.value })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.externalTrafficInformInterval')}
              >
                <InputNumber
                  min={5}
                  max={3600}
                  precision={0}
                  aria-label={t('pages.settings.externalTrafficInformInterval')}
                  value={allSetting.externalTrafficInformInterval}
                  onChange={onNumber((v) => updateSetting({ externalTrafficInformInterval: v }))}
                />
              </SettingListItem>
            </>
          ),
        },
        {
          key: '5',
          label: catTabLabel(
            <ClockCircleOutlined aria-hidden />,
            t('pages.settings.dateAndTime'),
            isMobile,
          ),
          children: (
            <>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.timeZone')}
                description={t('pages.settings.timeZoneDesc')}
              >
                <Input
                  value={allSetting.timeLocation}
                  onChange={(e) => updateSetting({ timeLocation: e.target.value })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.datepicker')}
                description={t('pages.settings.datepickerDescription')}
              >
                <Select
                  value={allSetting.datepicker || 'gregorian'}
                  onChange={(v) => updateSetting({ datepicker: v as 'gregorian' | 'jalalian' })}
                  style={{ width: '100%' }}
                  options={[
                    { value: 'gregorian', label: t('pages.settings.calendarGregorian') },
                    { value: 'jalalian', label: t('pages.settings.calendarJalalian') },
                  ]}
                />
              </SettingListItem>
            </>
          ),
        },
        {
          key: '6',
          label: catTabLabel(<ApartmentOutlined aria-hidden />, 'LDAP', isMobile),
          children: (
            <>
              <SettingListItem paddings="small" title={t('pages.settings.ldap.enable')}>
                <Switch
                  checked={allSetting.ldapEnable}
                  onChange={(v) => updateSetting({ ldapEnable: v })}
                />
              </SettingListItem>
              <SettingListItem paddings="small" title={t('pages.settings.ldap.host')}>
                <Input
                  value={allSetting.ldapHost}
                  onChange={(e) => updateSetting({ ldapHost: e.target.value })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.ldap.port')}
                badge={<DefaultSettingTag settingKey="ldapPort" value={allSetting.ldapPort} />}
              >
                <InputNumber
                  value={allSetting.ldapPort}
                  min={1}
                  max={65535}
                  style={{ width: '100%' }}
                  onChange={onNumber((v) => updateSetting({ ldapPort: v }))}
                />
              </SettingListItem>
              <SettingListItem paddings="small" title={t('pages.settings.ldap.useTls')}>
                <Switch
                  checked={allSetting.ldapUseTLS}
                  onChange={(v) => updateSetting({ ldapUseTLS: v })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.ldap.skipTlsVerify')}
                description={t('pages.settings.ldap.skipTlsVerifyDesc')}
              >
                <Switch
                  checked={allSetting.ldapInsecureSkipVerify}
                  disabled={!allSetting.ldapUseTLS}
                  onChange={(v) => updateSetting({ ldapInsecureSkipVerify: v })}
                />
              </SettingListItem>
              <SettingListItem paddings="small" title={t('pages.settings.ldap.bindDn')}>
                <Input
                  value={allSetting.ldapBindDN}
                  onChange={(e) => updateSetting({ ldapBindDN: e.target.value })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('password')}
                description={
                  allSetting.hasLdapPassword && !allSetting.clearLdapPassword
                    ? t('pages.settings.ldap.passwordConfigured')
                    : t('pages.settings.ldap.passwordUnconfigured')
                }
              >
                <SecretInput
                  value={allSetting.ldapPassword}
                  configured={allSetting.hasLdapPassword}
                  clearArmed={allSetting.clearLdapPassword}
                  placeholder={t('pages.settings.ldap.passwordPlaceholder')}
                  onChange={(v) => updateSetting({ ldapPassword: v })}
                  onClearArmedChange={(armed) => updateSetting({ clearLdapPassword: armed })}
                />
              </SettingListItem>
              <SettingListItem paddings="small" title={t('pages.settings.ldap.baseDn')}>
                <Input
                  value={allSetting.ldapBaseDN}
                  onChange={(e) => updateSetting({ ldapBaseDN: e.target.value })}
                />
              </SettingListItem>
              <SettingListItem paddings="small" title={t('pages.settings.ldap.userFilter')}>
                <Input
                  value={allSetting.ldapUserFilter}
                  onChange={(e) => updateSetting({ ldapUserFilter: e.target.value })}
                />
              </SettingListItem>
              <SettingListItem paddings="small" title={t('pages.settings.ldap.userAttr')}>
                <Input
                  value={allSetting.ldapUserAttr}
                  onChange={(e) => updateSetting({ ldapUserAttr: e.target.value })}
                />
              </SettingListItem>
              <SettingListItem paddings="small" title={t('pages.settings.ldap.vlessField')}>
                <Input
                  value={allSetting.ldapVlessField}
                  onChange={(e) => updateSetting({ ldapVlessField: e.target.value })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.ldap.flagField')}
                description={t('pages.settings.ldap.flagFieldDesc')}
              >
                <Input
                  value={allSetting.ldapFlagField}
                  onChange={(e) => updateSetting({ ldapFlagField: e.target.value })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.ldap.truthyValues')}
                description={t('pages.settings.ldap.truthyValuesDesc')}
              >
                <Input
                  value={allSetting.ldapTruthyValues}
                  onChange={(e) => updateSetting({ ldapTruthyValues: e.target.value })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.ldap.invertFlag')}
                description={t('pages.settings.ldap.invertFlagDesc')}
              >
                <Switch
                  checked={allSetting.ldapInvertFlag}
                  onChange={(v) => updateSetting({ ldapInvertFlag: v })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.ldap.syncSchedule')}
                description={t('pages.settings.ldap.syncScheduleDesc')}
              >
                <Input
                  value={allSetting.ldapSyncCron}
                  onChange={(e) => updateSetting({ ldapSyncCron: e.target.value })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.ldap.inboundTags')}
                description={t('pages.settings.ldap.inboundTagsDesc')}
              >
                <>
                  <Select
                    mode="multiple"
                    tagRender={selectTagRender}
                    value={ldapInboundTagList}
                    onChange={setLdapInboundTagList}
                    style={{ width: '100%' }}
                    options={inboundOptions}
                  />
                  {inboundOptions.length === 0 && (
                    <div className="ldap-no-inbounds">{t('pages.settings.ldap.noInbounds')}</div>
                  )}
                </>
              </SettingListItem>
              <SettingListItem paddings="small" title={t('pages.settings.ldap.autoCreate')}>
                <Switch
                  checked={allSetting.ldapAutoCreate}
                  onChange={(v) => updateSetting({ ldapAutoCreate: v })}
                />
              </SettingListItem>
              <SettingListItem paddings="small" title={t('pages.settings.ldap.autoDelete')}>
                <Switch
                  checked={allSetting.ldapAutoDelete}
                  onChange={(v) => updateSetting({ ldapAutoDelete: v })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.ldap.defaultTotalGb')}
                badge={
                  <DefaultSettingTag
                    settingKey="ldapDefaultTotalGB"
                    value={allSetting.ldapDefaultTotalGB}
                  />
                }
              >
                <InputNumber
                  value={allSetting.ldapDefaultTotalGB}
                  min={0}
                  style={{ width: '100%' }}
                  onChange={onNumber((v) => updateSetting({ ldapDefaultTotalGB: v }))}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.ldap.defaultExpiryDays')}
                badge={
                  <DefaultSettingTag
                    settingKey="ldapDefaultExpiryDays"
                    value={allSetting.ldapDefaultExpiryDays}
                  />
                }
              >
                <InputNumber
                  value={allSetting.ldapDefaultExpiryDays}
                  min={0}
                  style={{ width: '100%' }}
                  onChange={onNumber((v) => updateSetting({ ldapDefaultExpiryDays: v }))}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.ldap.defaultIpLimit')}
                badge={
                  <DefaultSettingTag
                    settingKey="ldapDefaultLimitIP"
                    value={allSetting.ldapDefaultLimitIP}
                  />
                }
              >
                <InputNumber
                  value={allSetting.ldapDefaultLimitIP}
                  min={0}
                  style={{ width: '100%' }}
                  onChange={onNumber((v) => updateSetting({ ldapDefaultLimitIP: v }))}
                />
              </SettingListItem>
            </>
          ),
        },
        {
          key: '7',
          label: catTabLabel(
            <BellOutlined aria-hidden />,
            t('pages.settings.inboundHealth'),
            isMobile,
          ),
          children: (
            <>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.inboundHealthEnable')}
                description={t('pages.settings.inboundHealthEnableDesc')}
              >
                <Switch
                  checked={allSetting.inboundHealthEnable}
                  onChange={(v) => updateSetting({ inboundHealthEnable: v })}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.inboundHealthInterval')}
                description={t('pages.settings.inboundHealthIntervalDesc')}
              >
                <InputNumber
                  min={1}
                  max={1440}
                  precision={0}
                  aria-label={t('pages.settings.inboundHealthInterval')}
                  value={allSetting.inboundHealthInterval}
                  disabled={!allSetting.inboundHealthEnable}
                  onChange={onNumber((v) => updateSetting({ inboundHealthInterval: v }))}
                />
              </SettingListItem>
              <SettingListItem
                paddings="small"
                title={t('pages.settings.inboundHealthThreshold')}
                description={t('pages.settings.inboundHealthThresholdDesc')}
              >
                <InputNumber
                  min={1}
                  max={100}
                  precision={0}
                  aria-label={t('pages.settings.inboundHealthThreshold')}
                  value={allSetting.inboundHealthThreshold}
                  disabled={!allSetting.inboundHealthEnable}
                  onChange={onNumber((v) => updateSetting({ inboundHealthThreshold: v }))}
                />
              </SettingListItem>
            </>
          ),
        },
      ]}
    />
  );
}

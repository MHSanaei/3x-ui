import { useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Dropdown, Space, Tag, Tooltip, Typography } from 'antd';
import { CopyOutlined, DownOutlined, EyeInvisibleOutlined, EyeOutlined } from '@ant-design/icons';

import { NativeSelect } from '@/components/form/NativeSelect';
import type { HostRecord } from '@/schemas/api/host';
import type { MixedAccount } from '@/schemas/protocols/inbound/mixed';

import { copyText } from './helpers';
import { endpointLabel, mixedEndpoints, mixedLinks } from './mixedLinks';
import type { DBInboundLike } from './types';

function Credentials({ account }: { account: MixedAccount }) {
  const { t } = useTranslation();
  const [visible, setVisible] = useState(false);
  const label = t(
    visible ? 'pages.inbounds.info.hideCredentials' : 'pages.inbounds.info.showCredentials',
  );
  return (
    <>
      <Tag className="value-tag">{visible ? `${account.user}:${account.pass}` : '••••:••••'}</Tag>
      <Tooltip title={label}>
        <Button
          size="small"
          type="text"
          aria-label={label}
          icon={visible ? <EyeInvisibleOutlined aria-hidden /> : <EyeOutlined aria-hidden />}
          onClick={() => setVisible(!visible)}
        />
      </Tooltip>
      <Tooltip title={t('copy')}>
        <Button
          size="small"
          type="text"
          icon={<CopyOutlined aria-hidden />}
          aria-label={t('copy')}
          onClick={() => copyText(`${account.user}:${account.pass}`, t)}
        />
      </Tooltip>
    </>
  );
}

function CopyButtons({ links }: { links: ReturnType<typeof mixedLinks> }) {
  const { t } = useTranslation();
  const items = [
    { key: 'socks5h', label: 'socks5h://', onClick: () => copyText(links.socks5h, t) },
  ];
  if (links.plain)
    items.push({
      key: 'plain',
      label: 'host:port:username:password',
      onClick: () => copyText(links.plain, t),
    });
  return (
    <Space size={4} wrap>
      <Button size="small" onClick={() => copyText(links.socks5, t)}>
        SOCKS5
      </Button>
      <Button size="small" onClick={() => copyText(links.http, t)}>
        HTTP
      </Button>
      <Button size="small" onClick={() => copyText(links.telegram, t)}>
        Telegram
      </Button>
      <Dropdown menu={{ items }} trigger={['click']}>
        <Button size="small">
          {t('more')} <DownOutlined aria-hidden />
        </Button>
      </Dropdown>
    </Space>
  );
}

interface Props {
  inbound: DBInboundLike;
  settings: Record<string, unknown>;
  hosts: HostRecord[];
  nodeAddress: string;
  publicHost?: string;
}

export default function MixedProxyLinks({
  inbound,
  settings,
  hosts,
  nodeAddress,
  publicHost = '',
}: Props) {
  const { t } = useTranslation();
  const endpoints = useMemo(
    () => mixedEndpoints(inbound, hosts, nodeAddress, window.location.hostname, publicHost),
    [inbound, hosts, nodeAddress, publicHost],
  );
  const [selected, setSelected] = useState('');
  const endpoint = endpoints.find((ep) => endpointLabel(ep) === selected) ?? endpoints[0];
  const label = t('pages.inbounds.info.proxyEndpoint');
  const accounts =
    settings.auth === 'password' && Array.isArray(settings.accounts) ? settings.accounts : [];
  return (
    <>
      <div className="info-row mixed-link-row">
        <dt>{label}</dt>
        <dd>
          {endpoints.length > 1 && endpoint ? (
            <NativeSelect
              size="small"
              aria-label={label}
              value={endpointLabel(endpoint)}
              onChange={setSelected}
              options={endpoints.map(endpointLabel).map((value) => ({ value, label: value }))}
            />
          ) : (
            <Tag className="value-tag">{endpoint ? endpointLabel(endpoint) : t('none')}</Tag>
          )}
        </dd>
      </div>
      {accounts.map((account, index) => {
        // Stored accounts can have empty credentials. Skip malformed rows in place
        // so the remaining numbers still match the inbound editor.
        if (typeof account?.user !== 'string' || typeof account?.pass !== 'string') return null;
        return (
          <div key={index} className="info-row mixed-link-row">
            <dt>
              {t('username')} #{index + 1}
            </dt>
            <dd className="account-row">
              <Credentials account={account} />
              {endpoint && <CopyButtons links={mixedLinks(endpoint, account)} />}
            </dd>
          </div>
        );
      })}
      {settings.auth === 'noauth' && endpoint && (
        <div className="info-row mixed-link-row">
          <dt>{t('copy')}</dt>
          <dd>
            <CopyButtons links={mixedLinks(endpoint)} />
          </dd>
        </div>
      )}
      {endpoint && (
        <div className="info-row mixed-link-row">
          <dt>SOCKS5H</dt>
          <dd>
            <Typography.Text type="secondary">
              {t('pages.inbounds.info.remoteDnsHint')}
            </Typography.Text>
          </dd>
        </div>
      )}
    </>
  );
}

import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useQuery } from '@tanstack/react-query';
import { Button, Dropdown, Space, Spin, Tag, Tooltip, Typography } from 'antd';
import { CopyOutlined, DownOutlined, EyeInvisibleOutlined, EyeOutlined } from '@ant-design/icons';

import { fetchMixedProxyLinks } from '@/api/mixedLinks';
import { keys } from '@/api/queryKeys';
import { NativeSelect } from '@/components/form/NativeSelect';
import type { MixedProxyAccount, MixedProxyLink } from '@/generated/zod';

import { copyText } from './helpers';

function Credentials({ account }: { account: MixedProxyAccount }) {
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

function CopyButtons({ links }: { links: MixedProxyLink }) {
  const { t } = useTranslation();
  const http = links.http.startsWith('https://') ? 'HTTPS' : 'HTTP';
  const items = [];
  if (links.socks5h)
    items.push({
      key: 'socks5h',
      label: 'socks5h://',
      onClick: () => copyText(links.socks5h, t),
    });
  if (links.plain)
    items.push({
      key: 'plain',
      label: 'host:port:username:password',
      onClick: () => copyText(links.plain, t),
    });
  return (
    <Space size={4} wrap>
      {links.socks5 && (
        <Button size="small" onClick={() => copyText(links.socks5, t)}>
          SOCKS5
        </Button>
      )}
      <Button size="small" onClick={() => copyText(links.http, t)}>
        {http}
      </Button>
      {links.telegram && (
        <Button size="small" onClick={() => copyText(links.telegram, t)}>
          Telegram
        </Button>
      )}
      {items.length > 0 && (
        <Dropdown menu={{ items }} trigger={['click']}>
          <Button size="small">
            {t('more')} <DownOutlined aria-hidden />
          </Button>
        </Dropdown>
      )}
    </Space>
  );
}

export default function MixedProxyLinks({
  inboundId,
  revision,
}: {
  inboundId: number;
  revision: string;
}) {
  const { t } = useTranslation();
  const query = useQuery({
    queryKey: keys.mixedLinks.byInbound(inboundId, revision),
    queryFn: () => fetchMixedProxyLinks(inboundId),
    // Read again on every open, but not on a return to the tab: a CIDR Host draws
    // new random addresses each time, which would swap the one being copied.
    staleTime: 0,
    refetchOnWindowFocus: false,
    // The links carry passwords, and HttpUtil already shows a refusal once.
    gcTime: 0,
    retry: false,
  });
  const [selected, setSelected] = useState(0);
  const endpoints = query.data?.endpoints ?? [];
  const index = selected < endpoints.length ? selected : 0;
  const endpoint = endpoints[index];
  const anonymous = endpoint?.links.find((links) => links.account === 0);
  const label = t('pages.inbounds.info.proxyEndpoint');
  return (
    <>
      <div className="info-row mixed-link-row">
        <dt>{label}</dt>
        <dd>
          {query.isLoading ? (
            <Spin size="small" />
          ) : endpoints.length > 1 ? (
            <NativeSelect
              size="small"
              aria-label={label}
              value={index}
              onChange={setSelected}
              options={endpoints.map(({ address }, value) => ({ value, label: address }))}
            />
          ) : (
            <Tag className="value-tag">{endpoint?.address ?? t('none')}</Tag>
          )}
        </dd>
      </div>
      {query.data?.accounts.map((account) => {
        const links = endpoint?.links.find((candidate) => candidate.account === account.number);
        return (
          <div key={account.number} className="info-row mixed-link-row">
            <dt>
              {t('username')} #{account.number}
            </dt>
            <dd className="account-row">
              <Credentials account={account} />
              {links && <CopyButtons links={links} />}
            </dd>
          </div>
        );
      })}
      {anonymous && (
        <div className="info-row mixed-link-row">
          <dt>{t('copy')}</dt>
          <dd>
            <CopyButtons links={anonymous} />
          </dd>
        </div>
      )}
      {endpoint?.links.some((links) => links.socks5h) && (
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

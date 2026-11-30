import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Alert,
  Button,
  Empty,
  ConfigProvider,
  Input,
  Layout,
  Modal,
  Radio,
  Select,
  Space,
  Spin,
  Table,
  Tag,
  Typography,
  message,
} from 'antd';
import { ReloadOutlined, StopOutlined, UnlockOutlined } from '@ant-design/icons';

import AppSidebar from '@/layouts/AppSidebar';
import { selectTagRender } from '@/components/form';
import { useTheme } from '@/hooks/useTheme';
import { HttpUtil } from '@/utils';
import { setMessageInstance } from '@/utils/messageBus';
import BandwidthChart, {
  type BandwidthMode,
  type BandwidthPeriod,
  type BandwidthPoint,
} from './BandwidthChart';
import PortPieChart, { type DestinationPort } from './PortPieChart';
import './AbusePage.css';

type Account = {
  email: string;
  connections: number;
  blocked: number;
  sourceIps: number;
  lastSeen: number;
  windowUp: number;
  windowDown: number;
  online: boolean;
  onlineIps: number;
};
type Source = { ip: string; users: string; connections: number; lastSeen: number; canBan: boolean };
type Target = {
  address: string;
  network: string;
  port: number;
  connections: number;
  blocked: number;
  lastSeen: number;
};
type AccountDetails = {
  allowedTargets: Target[];
  blockedTargets: Target[];
  ports: DestinationPort[];
};
type TargetMode = 'allowed' | 'blocked';
type Summary = {
  logEnabled: boolean;
  statsEnabled: boolean;
  connections: number;
  blocked: number;
  onlineAvailable: boolean;
  onlineAccounts: number;
  generatedAt: number;
  accounts: Account[];
  sources: Source[];
};
type Bans = { available: boolean; jail: string; ips: string[] };
const PAGE_SIZE_OPTIONS = [10, 20, 50, 100];
const PAGE_SIZE_CHANGER = { showSearch: false };

function bytes(value: number) {
  if (value < 1024) return `${value} B`;
  const unit = Math.min(4, Math.floor(Math.log(value) / Math.log(1024)));
  return `${(value / 1024 ** unit).toFixed(2)} ${['B', 'KiB', 'MiB', 'GiB', 'TiB'][unit]}`;
}

export default function AbusePage() {
  const { t } = useTranslation();
  const { antdThemeConfig } = useTheme();
  const [messageApi, messageHolder] = message.useMessage();
  const [modal, modalHolder] = Modal.useModal();
  const [hours, setHours] = useState(24);
  const [accountPageSize, setAccountPageSize] = useState(10);
  const [targetPageSize, setTargetPageSize] = useState(10);
  const [targetMode, setTargetMode] = useState<TargetMode>('allowed');
  const [sourcePageSize, setSourcePageSize] = useState(10);
  const [summary, setSummary] = useState<Summary | null>(null);
  const [bans, setBans] = useState<Bans | null>(null);
  const [detailEmail, setDetailEmail] = useState('');
  const [detailResponse, setDetailResponse] = useState<{
    email: string;
    hours: number;
    data: AccountDetails | null;
  } | null>(null);
  const [chartEmails, setChartEmails] = useState<string[]>([]);
  const chartInitialized = useRef(false);
  const [period, setPeriod] = useState<BandwidthPeriod>('1h');
  const [mode, setMode] = useState<BandwidthMode>('total');
  const [points, setPoints] = useState<BandwidthPoint[]>([]);
  const [chartUpdatedAt, setChartUpdatedAt] = useState(0);
  const [ip, setIP] = useState('');
  const [loading, setLoading] = useState(false);

  useEffect(() => setMessageInstance(messageApi), [messageApi]);

  const refresh = useCallback(async () => {
    setLoading(true);
    try {
      const [stats, blocked] = await Promise.all([
        HttpUtil.get<Summary>('/panel/api/abuse/summary', { hours }, { silent: true }),
        HttpUtil.get<Bans>('/panel/api/abuse/bans', undefined, { silent: true }),
      ]);
      if (!stats.success) messageApi.error(stats.msg);
      if (!blocked.success) messageApi.error(blocked.msg);
      if (stats.success && stats.obj) {
        setSummary(stats.obj);
        setDetailEmail((current) => current || stats.obj?.accounts[0]?.email || '');
        if (!chartInitialized.current) {
          setChartEmails(stats.obj.accounts.slice(0, 20).map((account) => account.email));
          chartInitialized.current = true;
        }
      }
      if (blocked.success && blocked.obj) setBans(blocked.obj);
    } finally {
      setLoading(false);
    }
  }, [hours, messageApi]);

  useEffect(() => {
    const first = window.setTimeout(() => void refresh(), 0);
    const timer = window.setInterval(() => void refresh(), 10000);
    return () => {
      window.clearTimeout(first);
      window.clearInterval(timer);
    };
  }, [refresh]);

  useEffect(() => {
    if (chartEmails.length === 0) {
      return;
    }
    const load = async () => {
      const result = await HttpUtil.get<BandwidthPoint[]>(
        '/panel/api/abuse/bandwidth',
        { email: chartEmails, period },
        { silent: true },
      );
      if (result.success && result.obj) {
        setPoints(result.obj);
        setChartUpdatedAt(Math.floor(Date.now() / 1000));
      }
    };
    void load();
    const interval = period === '1w' || period === '1mo' ? 60000 : period === '1d' ? 30000 : 10000;
    const timer = window.setInterval(() => void load(), interval);
    return () => window.clearInterval(timer);
  }, [chartEmails, period]);

  useEffect(() => {
    if (!detailEmail || !summary?.statsEnabled) return;
    let current = true;
    void HttpUtil.get<AccountDetails>(
      '/panel/api/abuse/account',
      { email: detailEmail, hours },
      { silent: true },
    ).then((result) => {
      if (current)
        setDetailResponse({ email: detailEmail, hours, data: result.success ? result.obj : null });
    });
    return () => {
      current = false;
    };
  }, [detailEmail, hours, summary?.generatedAt, summary?.statsEnabled]);

  const setBan = (target: string, ban: boolean) => {
    modal.confirm({
      title: t(ban ? 'pages.abuse.confirmBan' : 'pages.abuse.confirmUnban', { ip: target }),
      okType: ban ? 'danger' : 'primary',
      onOk: async () => {
        const result = await HttpUtil.post(`/panel/api/abuse/${ban ? 'ban' : 'unban'}`, {
          ip: target,
        });
        if (!result.success) throw new Error(result.msg);
        setIP('');
        await refresh();
      },
    });
  };

  const accountColumns = [
    { title: t('pages.abuse.account'), dataIndex: 'email', key: 'email' },
    { title: t('pages.abuse.upload'), dataIndex: 'windowUp', key: 'up', render: bytes },
    { title: t('pages.abuse.download'), dataIndex: 'windowDown', key: 'down', render: bytes },
    {
      title: t('pages.abuse.online'),
      key: 'online',
      render: (_: unknown, row: Account) =>
        summary?.onlineAvailable
          ? row.online
            ? t('pages.abuse.onlineNow', { count: row.onlineIps })
            : '—'
          : '—',
    },
    { title: t('pages.abuse.visits'), dataIndex: 'connections', key: 'connections' },
    { title: t('pages.abuse.blocked'), dataIndex: 'blocked', key: 'blocked' },
    { title: t('pages.abuse.sourceIPs'), dataIndex: 'sourceIps', key: 'sourceIps' },
  ];
  const details =
    detailResponse?.email === detailEmail && detailResponse.hours === hours
      ? detailResponse.data
      : null;
  const targetRows =
    targetMode === 'allowed' ? (details?.allowedTargets ?? []) : (details?.blockedTargets ?? []);

  return (
    <ConfigProvider theme={antdThemeConfig}>
      {messageHolder}
      {modalHolder}
      <Layout className="abuse-layout">
        <AppSidebar />
        <Layout className="content-shell">
          <Layout.Content id="content-layout" className="content-area abuse-content">
            <div className="abuse-header">
              <Typography.Title level={3}>{t('menu.abuse')}</Typography.Title>
              <Space wrap>
                <Radio.Group
                  value={hours}
                  onChange={(event) => setHours(event.target.value)}
                  options={[
                    { label: '24h', value: 24 },
                    { label: '7d', value: 168 },
                  ]}
                  optionType="button"
                />
                <Button
                  icon={<ReloadOutlined aria-hidden />}
                  title={t('refresh')}
                  onClick={() => void refresh()}
                />
              </Space>
            </div>
            <Spin spinning={loading && !summary} aria-live="off">
              {summary && !summary.logEnabled && (
                <Alert type="warning" showIcon message={t('pages.abuse.logOff')} />
              )}
              {summary?.logEnabled && !summary.statsEnabled && (
                <Alert type="info" showIcon message={t('pages.abuse.statsOff')} />
              )}
              {summary?.statsEnabled && (
                <>
                  <div className="abuse-metrics">
                    <div>
                      <span>{t('pages.abuse.onlineAccounts')}</span>
                      <strong>
                        {summary.onlineAvailable ? summary.onlineAccounts.toLocaleString() : '—'}
                      </strong>
                    </div>
                    <div>
                      <span>{t('pages.abuse.blocked')}</span>
                      <strong>{summary.blocked.toLocaleString()}</strong>
                    </div>
                    <div>
                      <span>{t('pages.abuse.accounts')}</span>
                      <strong>{summary.accounts.length}</strong>
                    </div>
                  </div>
                  <section className="abuse-section">
                    <Typography.Title level={5}>{t('pages.abuse.accounts')}</Typography.Title>
                    <Table
                      rowKey="email"
                      size="small"
                      pagination={{
                        pageSize: accountPageSize,
                        pageSizeOptions: PAGE_SIZE_OPTIONS,
                        showSizeChanger: summary.accounts.length > 10 ? PAGE_SIZE_CHANGER : false,
                        onShowSizeChange: (_, size) => setAccountPageSize(size),
                      }}
                      scroll={{ x: 850 }}
                      dataSource={summary.accounts}
                      columns={accountColumns}
                      onRow={(row) => ({
                        onClick: () => setDetailEmail(row.email),
                        className: row.email === detailEmail ? 'abuse-selected' : '',
                      })}
                    />
                  </section>
                  <section className="abuse-section">
                    <div className="abuse-section-header">
                      <Typography.Title level={5}>{t('pages.abuse.bandwidth')}</Typography.Title>
                      <Space wrap>
                        <Select<BandwidthPeriod>
                          aria-label={t('pages.abuse.period')}
                          value={period}
                          style={{ width: 120 }}
                          options={(
                            ['5m', '15m', '30m', '1h', '1d', '1w', '1mo'] as BandwidthPeriod[]
                          ).map((value) => ({
                            value,
                            label: t(`pages.abuse.periods.${value}`),
                          }))}
                          onChange={setPeriod}
                        />
                        <Radio.Group
                          value={mode}
                          onChange={(event) => setMode(event.target.value as BandwidthMode)}
                          optionType="button"
                          options={[
                            { label: t('pages.abuse.total'), value: 'total' },
                            { label: t('pages.abuse.download'), value: 'down' },
                            { label: t('pages.abuse.upload'), value: 'up' },
                          ]}
                        />
                      </Space>
                    </div>
                    <Select
                      mode="multiple"
                      tagRender={selectTagRender}
                      aria-label={t('pages.abuse.accounts')}
                      value={chartEmails}
                      className="abuse-chart-users"
                      placeholder={t('pages.abuse.selectAccounts')}
                      options={summary.accounts.map((account) => ({
                        value: account.email,
                        label: account.email,
                      }))}
                      onChange={(values) => setChartEmails(values.slice(0, 20))}
                    />
                    {chartEmails.length > 0 &&
                      chartUpdatedAt > 0 &&
                      (points.length > 0 ? (
                        <BandwidthChart
                          emails={chartEmails}
                          points={points}
                          period={period}
                          mode={mode}
                          updatedAt={chartUpdatedAt}
                        />
                      ) : (
                        <Empty description={t('pages.abuse.noBandwidth')} />
                      ))}
                    <Typography.Text type="secondary">
                      {t('pages.abuse.bandwidthHint')}
                    </Typography.Text>
                  </section>
                  <section className="abuse-section abuse-destinations">
                    <div className="abuse-destination-grid">
                      <div className="abuse-destination-table">
                        <div className="abuse-section-header">
                          <Typography.Title level={5}>
                            {t('pages.abuse.accountTargets', { account: detailEmail })}
                          </Typography.Title>
                          <Space wrap>
                            <Select
                              aria-label={t('pages.abuse.account')}
                              value={detailEmail || undefined}
                              style={{ minWidth: 180 }}
                              options={summary.accounts.map((account) => ({
                                value: account.email,
                                label: account.email,
                              }))}
                              onChange={setDetailEmail}
                            />
                            <Radio.Group
                              value={targetMode}
                              onChange={(event) => setTargetMode(event.target.value as TargetMode)}
                              optionType="button"
                              options={[
                                { label: t('pages.abuse.allowedTargets'), value: 'allowed' },
                                { label: t('pages.abuse.blockedTargets'), value: 'blocked' },
                              ]}
                            />
                          </Space>
                        </div>
                        <Table
                          key={targetMode}
                          rowKey={(row: Target) => `${row.network}:${row.address}:${row.port}`}
                          size="small"
                          pagination={{
                            pageSize: targetPageSize,
                            pageSizeOptions: PAGE_SIZE_OPTIONS,
                            showSizeChanger: targetRows.length > 10 ? PAGE_SIZE_CHANGER : false,
                            onShowSizeChange: (_, size) => setTargetPageSize(size),
                          }}
                          scroll={{ x: 550 }}
                          dataSource={targetRows}
                          columns={[
                            {
                              title: t('pages.abuse.target'),
                              dataIndex: 'address',
                              width: 205,
                              render: (value: string) => (
                                <Typography.Text
                                  copyable={{ text: value }}
                                  style={{ overflowWrap: 'anywhere' }}
                                >
                                  {value}
                                </Typography.Text>
                              ),
                            },
                            {
                              title: t('pages.abuse.port'),
                              key: 'port',
                              render: (_: unknown, row: Target) =>
                                `${row.network.toUpperCase()} ${row.port}`,
                            },
                            {
                              title: t(
                                targetMode === 'allowed'
                                  ? 'pages.abuse.visits'
                                  : 'pages.abuse.blocked',
                              ),
                              dataIndex: targetMode === 'allowed' ? 'connections' : 'blocked',
                            },
                            {
                              title: t('pages.abuse.lastSeen'),
                              dataIndex: 'lastSeen',
                              render: (value: number) => new Date(value * 1000).toLocaleString(),
                            },
                          ]}
                        />
                      </div>
                      <div className="abuse-destination-ports">
                        <Typography.Title level={5}>
                          {t('pages.abuse.accountPorts')}
                        </Typography.Title>
                        <div className="abuse-port-plot">
                          <PortPieChart ports={details?.ports ?? []} />
                        </div>
                      </div>
                    </div>
                  </section>
                  <section className="abuse-section">
                    <Typography.Title level={5}>{t('pages.abuse.sourceIPs')}</Typography.Title>
                    <Table
                      rowKey="ip"
                      size="small"
                      pagination={{
                        pageSize: sourcePageSize,
                        pageSizeOptions: PAGE_SIZE_OPTIONS,
                        showSizeChanger: summary.sources.length > 10 ? PAGE_SIZE_CHANGER : false,
                        onShowSizeChange: (_, size) => setSourcePageSize(size),
                      }}
                      scroll={{ x: 620 }}
                      dataSource={summary.sources}
                      columns={[
                        { title: 'IP', dataIndex: 'ip' },
                        { title: t('pages.abuse.accounts'), dataIndex: 'users' },
                        { title: t('pages.abuse.visits'), dataIndex: 'connections' },
                        {
                          title: '',
                          key: 'action',
                          render: (_: unknown, row: Source) => (
                            <Button
                              icon={<StopOutlined aria-hidden />}
                              title={t('pages.abuse.ban')}
                              size="small"
                              disabled={
                                !bans?.available || !row.canBan || bans.ips.includes(row.ip)
                              }
                              onClick={() => setBan(row.ip, true)}
                            />
                          ),
                        },
                      ]}
                    />
                  </section>
                </>
              )}
              <section className="abuse-section">
                <Typography.Title level={5}>{t('pages.abuse.bans')}</Typography.Title>
                {!bans?.available ? (
                  <Alert type="warning" showIcon message={t('pages.abuse.bansUnavailable')} />
                ) : (
                  <>
                    <Space.Compact className="abuse-ban-input">
                      <Input
                        aria-label="IP"
                        value={ip}
                        placeholder="IPv4 / IPv6"
                        onChange={(event) => setIP(event.target.value)}
                      />
                      <Button
                        danger
                        icon={<StopOutlined aria-hidden />}
                        disabled={!ip.trim()}
                        onClick={() => setBan(ip.trim(), true)}
                      >
                        {t('pages.abuse.ban')}
                      </Button>
                    </Space.Compact>
                    <div className="abuse-bans">
                      {bans.ips.map((address) => (
                        <Tag key={address} closable={false}>
                          {address}{' '}
                          <Button
                            size="small"
                            type="text"
                            icon={<UnlockOutlined aria-hidden />}
                            title={t('pages.abuse.unban')}
                            onClick={() => setBan(address, false)}
                          />
                        </Tag>
                      ))}
                    </div>
                  </>
                )}
              </section>
            </Spin>
          </Layout.Content>
        </Layout>
      </Layout>
    </ConfigProvider>
  );
}

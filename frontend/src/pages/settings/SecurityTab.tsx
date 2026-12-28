import { useCallback, useEffect, useId, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Button,
  Empty,
  Form,
  Input,
  Modal,
  QRCode,
  Select,
  Space,
  Spin,
  Switch,
  Tabs,
  Tag,
  message,
} from 'antd';
import { ApiOutlined, SafetyOutlined, UserOutlined } from '@ant-design/icons';
import { endPanelSession } from '@/api/inboundInvalidation';
import { ClipboardManager, HttpUtil, IntlUtil, RandomUtil } from '@/utils';
import type { AllSetting } from '@/models/setting';
import { SettingListItem } from '@/components/ui';
import { useDatepicker } from '@/hooks/useDatepicker';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import { catTabLabel } from './catTabLabel';
import { fitsInQrCode } from '../inbounds/qr/capacity';
import TwoFactorModal from './TwoFactorModal';
import './SecurityTab.css';

interface ApiMsg<T = unknown> {
  success?: boolean;
  msg?: string;
  obj?: T;
}

type ApiTokenScope = 'admin' | 'monitor' | 'node-sync' | 'node-admin';

interface ApiTokenRow {
  id: number;
  name: string;
  enabled: boolean;
  createdAt: number;
  scope: ApiTokenScope;
  expiresAt: number;
}

interface SecurityTabProps {
  allSetting: AllSetting;
  updateSetting: (patch: Partial<AllSetting>) => void;
  saveSetting: (payload: Partial<AllSetting> & Record<string, unknown>) => Promise<unknown>;
  confirmLeave?: (action: () => void | Promise<void>) => void;
}

const UNIX_MILLISECONDS_THRESHOLD = 100_000_000_000;

// The panel serves MCP under its URI path, so the bare /panel/api/mcp is wrong there.
function mcpEndpointUrl(): string {
  return new URL(`${window.X_UI_BASE_PATH || '/'}panel/api/mcp`, window.location.origin).href;
}

function TokenQr({ token, scope }: { token: string; scope: string }) {
  const { t } = useTranslation();
  const [visible, setVisible] = useState(false);
  const panel = new URL(window.location.origin);
  panel.pathname = window.X_UI_BASE_PATH || '/';
  const value = JSON.stringify({ type: '3x-ui', version: 1, url: panel.href, token });

  return (
    <div className="api-token-qr">
      <Button size="small" aria-expanded={visible} onClick={() => setVisible(!visible)}>
        {visible
          ? t('pages.settings.security.hideTokenQr')
          : t('pages.settings.security.showTokenQr')}
      </Button>
      {visible &&
        (fitsInQrCode(value) ? (
          <>
            <strong>
              {t('pages.settings.security.apiTokenScope')} · {scope}
            </strong>
            <span>{t('pages.settings.security.tokenQrWarning')}</span>
            <code dir="ltr">{panel.href}</code>
            <QRCode
              value={value}
              type="svg"
              size={224}
              errorLevel="L"
              color="#000000"
              bgColor="#ffffff"
            />
          </>
        ) : (
          <span>{t('qrTooLong')}</span>
        ))}
    </div>
  );
}

function apiTokenCreatedAtMilliseconds(createdAt: number): number {
  return createdAt < UNIX_MILLISECONDS_THRESHOLD ? createdAt * 1000 : createdAt;
}

type TfaType = 'set' | 'confirm';

interface TfaState {
  open: boolean;
  title: string;
  description: string;
  token: string;
  type: TfaType;
  onConfirm: (success: boolean, code?: string) => void;
}

const TFA_INITIAL: TfaState = {
  open: false,
  title: '',
  description: '',
  token: '',
  type: 'set',
  onConfirm: () => {},
};

async function fetchApiTokenRows(): Promise<ApiTokenRow[] | null> {
  const msg = (await HttpUtil.get('/panel/api/setting/apiTokens')) as ApiMsg<ApiTokenRow[]>;
  if (!msg?.success) return null;
  return Array.isArray(msg.obj) ? msg.obj : [];
}

export default function SecurityTab({
  allSetting,
  updateSetting,
  saveSetting,
  confirmLeave,
}: SecurityTabProps) {
  const { t } = useTranslation();
  const uid = useId();
  const { isMobile } = useMediaQuery();
  const { datepicker } = useDatepicker();
  const [modal, modalContextHolder] = Modal.useModal();
  const [messageApi, messageContextHolder] = message.useMessage();

  const [tfa, setTfa] = useState<TfaState>(TFA_INITIAL);
  const [user, setUser] = useState({
    oldUsername: '',
    oldPassword: '',
    newUsername: '',
    newPassword: '',
  });
  const [updating, setUpdating] = useState(false);

  const [apiTokens, setApiTokens] = useState<ApiTokenRow[]>([]);
  const [apiTokensLoading, setApiTokensLoading] = useState(true);
  const [createOpen, setCreateOpen] = useState(false);
  const [createName, setCreateName] = useState('');
  const [createScope, setCreateScope] = useState<ApiTokenScope>('admin');
  const [creating, setCreating] = useState(false);
  const [createdToken, setCreatedToken] = useState<{
    name: string;
    token: string;
    scope: ApiTokenScope;
  } | null>(null);

  const openTfa = useCallback((opts: Omit<TfaState, 'open'>) => {
    setTfa({ ...opts, open: true });
  }, []);

  const onTfaConfirm = useCallback(
    (success: boolean, code?: string) => {
      tfa.onConfirm(success, code);
    },
    [tfa],
  );

  function updateUserField<K extends keyof typeof user>(key: K, value: string) {
    setUser((prev) => ({ ...prev, [key]: value }));
  }

  const sendUpdateUser = useCallback(
    async (twoFactorCode = '') => {
      setUpdating(true);
      try {
        const msg = (await HttpUtil.post('/panel/api/setting/updateUser', {
          ...user,
          twoFactorCode,
        })) as ApiMsg;
        if (msg?.success) {
          endPanelSession();
          await HttpUtil.post('/logout');
          const basePath = window.X_UI_BASE_PATH || '/';
          window.location.replace(basePath);
        }
      } finally {
        setUpdating(false);
      }
    },
    [user],
  );

  function startUpdateUser() {
    if (allSetting.twoFactorEnable) {
      openTfa({
        title: t('pages.settings.security.twoFactorModalChangeCredentialsTitle'),
        description: t('pages.settings.security.twoFactorModalChangeCredentialsStep'),
        token: '',
        type: 'confirm',
        onConfirm: (ok: boolean, code?: string) => {
          if (ok) sendUpdateUser(code || '');
        },
      });
    } else {
      void sendUpdateUser();
    }
  }

  function onUpdateUserClick() {
    if (confirmLeave) {
      confirmLeave(startUpdateUser);
    } else {
      startUpdateUser();
    }
  }

  const loadApiTokens = useCallback(async () => {
    setApiTokensLoading(true);
    try {
      const rows = await fetchApiTokenRows();
      if (rows) setApiTokens(rows);
    } finally {
      setApiTokensLoading(false);
    }
  }, []);

  useEffect(() => {
    let unmounted = false;
    void (async () => {
      try {
        const rows = await fetchApiTokenRows();
        if (!unmounted && rows) setApiTokens(rows);
      } finally {
        if (!unmounted) setApiTokensLoading(false);
      }
    })();
    return () => {
      unmounted = true;
    };
  }, []);

  async function copyText(text: string) {
    if (!text) return;
    const ok = await ClipboardManager.copyText(text);
    if (ok) messageApi.success(t('copySuccess'));
    else messageApi.error(t('copyFail'));
  }

  function openCreateModal() {
    setCreateName('');
    setCreateScope('admin');
    setCreateOpen(true);
  }

  async function confirmCreateToken() {
    const name = createName.trim();
    if (!name) {
      messageApi.error(t('pages.settings.security.apiTokenNameRequired') || 'Name is required');
      return;
    }
    setCreating(true);
    try {
      const msg = (await HttpUtil.post('/panel/api/setting/apiTokens/create', {
        name,
        scope: createScope,
      })) as ApiMsg<{ token?: string }>;
      if (msg?.success) {
        setCreateOpen(false);
        await loadApiTokens();
        if (msg.obj?.token) {
          setCreatedToken({ name, token: msg.obj.token, scope: createScope });
        }
      }
    } finally {
      setCreating(false);
    }
  }

  function confirmDeleteToken(row: ApiTokenRow) {
    modal.confirm({
      title: `${t('delete')} "${row.name}"?`,
      content:
        t('pages.settings.security.apiTokenDeleteWarning') ||
        'Any caller using this token will stop authenticating immediately.',
      okText: t('delete'),
      cancelText: t('cancel'),
      okType: 'danger',
      onOk: async () => {
        const msg = (await HttpUtil.post(`/panel/api/setting/apiTokens/delete/${row.id}`, {
          expectedScope: row.scope,
        })) as ApiMsg;
        if (msg?.success) await loadApiTokens();
      },
    });
  }

  async function toggleTokenEnabled(row: ApiTokenRow) {
    const target = !row.enabled;
    const msg = (await HttpUtil.post(`/panel/api/setting/apiTokens/setEnabled/${row.id}`, {
      enabled: target,
      expectedScope: row.scope,
    })) as ApiMsg;
    if (msg?.success) {
      setApiTokens((prev) => prev.map((r) => (r.id === row.id ? { ...r, enabled: target } : r)));
    }
  }

  function formatTokenDate(ts: number): string {
    if (!ts) return '';
    return IntlUtil.formatDate(apiTokenCreatedAtMilliseconds(ts), datepicker);
  }

  const scopeMeta: Record<ApiTokenScope, { label: string; description: string; color: string }> = {
    admin: {
      label: t('pages.settings.security.apiTokenScopeAdmin'),
      description: t('pages.settings.security.apiTokenScopeAdminDesc'),
      color: 'red',
    },
    monitor: {
      label: t('pages.settings.security.apiTokenScopeMonitor'),
      description: t('pages.settings.security.apiTokenScopeMonitorDesc'),
      color: 'blue',
    },
    'node-sync': {
      label: t('pages.settings.security.apiTokenScopeNodeSync'),
      description: t('pages.settings.security.apiTokenScopeNodeSyncDesc'),
      color: 'gold',
    },
    'node-admin': {
      label: t('pages.settings.security.apiTokenScopeNodeAdmin'),
      description: t('pages.settings.security.apiTokenScopeNodeAdminDesc'),
      color: 'purple',
    },
  };

  function toggleTwoFactor() {
    if (!allSetting.twoFactorEnable) {
      const newToken = RandomUtil.randomBase32String();
      openTfa({
        title: t('pages.settings.security.twoFactorModalSetTitle'),
        description: '',
        token: newToken,
        type: 'set',
        onConfirm: (ok: boolean) => {
          if (ok) {
            messageApi.success(t('pages.settings.security.twoFactorModalSetSuccess'));
            updateSetting({ twoFactorToken: newToken, twoFactorEnable: true });
          } else {
            updateSetting({ twoFactorEnable: false });
          }
        },
      });
    } else {
      openTfa({
        title: t('pages.settings.security.twoFactorModalDeleteTitle'),
        description: t('pages.settings.security.twoFactorModalRemoveStep'),
        token: '',
        type: 'confirm',
        onConfirm: async (ok: boolean, code?: string) => {
          if (!ok) return;
          const next = {
            ...allSetting,
            twoFactorEnable: false,
            twoFactorToken: '',
            twoFactorCode: code || '',
          };
          const msg = (await saveSetting(next)) as ApiMsg;
          if (msg?.success) {
            messageApi.success(t('pages.settings.security.twoFactorModalDeleteSuccess'));
            updateSetting({ twoFactorEnable: false, twoFactorToken: '', hasTwoFactorToken: false });
          }
        },
      });
    }
  }

  return (
    <>
      {messageContextHolder}
      {modalContextHolder}
      <Tabs
        defaultActiveKey="1"
        items={[
          {
            key: '1',
            label: catTabLabel(
              <UserOutlined aria-hidden />,
              t('pages.settings.security.admin'),
              isMobile,
            ),
            children: (
              <>
                <SettingListItem paddings="small" title={t('pages.settings.oldUsername')}>
                  <Input
                    value={user.oldUsername}
                    autoComplete="username"
                    onChange={(e) => updateUserField('oldUsername', e.target.value)}
                  />
                </SettingListItem>
                <SettingListItem paddings="small" title={t('pages.settings.currentPassword')}>
                  <Input.Password
                    value={user.oldPassword}
                    autoComplete="current-password"
                    onChange={(e) => updateUserField('oldPassword', e.target.value)}
                  />
                </SettingListItem>
                <SettingListItem paddings="small" title={t('pages.settings.newUsername')}>
                  <Input
                    value={user.newUsername}
                    onChange={(e) => updateUserField('newUsername', e.target.value)}
                  />
                </SettingListItem>
                <SettingListItem paddings="small" title={t('pages.settings.newPassword')}>
                  <Input.Password
                    value={user.newPassword}
                    autoComplete="new-password"
                    onChange={(e) => updateUserField('newPassword', e.target.value)}
                  />
                </SettingListItem>
                <div className="security-actions">
                  <Space style={{ padding: '0 20px' }}>
                    <Button type="primary" loading={updating} onClick={onUpdateUserClick}>
                      {t('confirm')}
                    </Button>
                  </Space>
                </div>
              </>
            ),
          },
          {
            key: '2',
            label: catTabLabel(
              <SafetyOutlined aria-hidden />,
              t('pages.settings.security.twoFactor'),
              isMobile,
            ),
            children: (
              <SettingListItem
                paddings="small"
                title={t('pages.settings.security.twoFactorEnable')}
                description={t('pages.settings.security.twoFactorEnableDesc')}
              >
                <Switch checked={allSetting.twoFactorEnable} onClick={toggleTwoFactor} />
              </SettingListItem>
            ),
          },
          {
            key: '3',
            label: catTabLabel(<ApiOutlined aria-hidden />, t('pages.nodes.apiToken'), isMobile),
            children: (
              <>
                <SettingListItem
                  paddings="small"
                  title={t('pages.settings.security.mcpEnable')}
                  description={t('pages.settings.security.mcpEnableDesc')}
                >
                  <Switch
                    checked={allSetting.mcpEnable}
                    onChange={(v) => updateSetting({ mcpEnable: v })}
                  />
                </SettingListItem>
                {allSetting.mcpEnable && (
                  <SettingListItem
                    paddings="small"
                    title={t('pages.settings.security.mcpEndpoint')}
                    description={t('pages.settings.security.mcpEndpointDesc')}
                  >
                    <>
                      <div className="api-token-value-wrap">
                        <code className="api-token-value" dir="ltr">
                          {mcpEndpointUrl()}
                        </code>
                        <Button size="small" onClick={() => copyText(mcpEndpointUrl())}>
                          {t('copy')}
                        </Button>
                      </div>
                      <code className="mcp-auth-header" dir="ltr">
                        Authorization: Bearer &lt;token&gt;
                      </code>
                    </>
                  </SettingListItem>
                )}
                <div className="api-token-section">
                  <div className="api-token-header">
                    <p className="api-token-hint">{t('pages.settings.security.apiTokenHint')}</p>
                    <Button type="primary" size="small" onClick={openCreateModal}>
                      + {t('pages.settings.security.apiTokenNew') || 'New token'}
                    </Button>
                  </div>
                  <Spin aria-live="off" spinning={apiTokensLoading}>
                    {!apiTokens.length && !apiTokensLoading && (
                      <Empty
                        description={t('pages.settings.security.apiTokenEmpty') || 'No tokens yet'}
                      />
                    )}
                    {apiTokens.map((row) => (
                      <div
                        key={row.id}
                        className={`api-token-row${row.enabled ? '' : ' disabled'}`}
                      >
                        <div className="api-token-row-head">
                          <div className="api-token-name-wrap">
                            <div className="api-token-name-line">
                              <span id={`${uid}-token-${row.id}`} className="api-token-name">
                                {row.name}
                              </span>
                              <Tag color={scopeMeta[row.scope].color}>
                                {scopeMeta[row.scope].label}
                              </Tag>
                            </div>
                            <span className="api-token-created">
                              {formatTokenDate(row.createdAt)}
                            </span>
                          </div>
                          <div className="api-token-actions">
                            <Switch
                              size="small"
                              aria-labelledby={`${uid}-token-${row.id}`}
                              checked={row.enabled}
                              onChange={() => toggleTokenEnabled(row)}
                            />
                            <Button
                              size="small"
                              danger
                              type="text"
                              onClick={() => confirmDeleteToken(row)}
                            >
                              {t('delete')}
                            </Button>
                          </div>
                        </div>
                      </div>
                    ))}
                  </Spin>
                </div>
              </>
            ),
          },
        ]}
      />

      <Modal
        open={createOpen}
        title={t('pages.settings.security.apiTokenNew') || 'New API token'}
        confirmLoading={creating}
        okText={t('confirm')}
        cancelText={t('cancel')}
        onOk={confirmCreateToken}
        onCancel={() => setCreateOpen(false)}
      >
        <Form layout="vertical">
          <Form.Item
            label={t('pages.settings.security.apiTokenName') || 'Name'}
            htmlFor={`${uid}-tokenName`}
            required
          >
            <Input
              id={`${uid}-tokenName`}
              value={createName}
              maxLength={64}
              placeholder={
                t('pages.settings.security.apiTokenNamePlaceholder') || 'e.g. central-panel-a'
              }
              onChange={(e) => setCreateName(e.target.value)}
              onPressEnter={confirmCreateToken}
            />
          </Form.Item>
          <Form.Item
            label={t('pages.settings.security.apiTokenScope')}
            extra={scopeMeta[createScope].description}
            required
          >
            <Select
              aria-label={t('pages.settings.security.apiTokenScope')}
              value={createScope}
              options={(Object.keys(scopeMeta) as ApiTokenScope[]).map((scope) => ({
                value: scope,
                label: scopeMeta[scope].label,
              }))}
              onChange={setCreateScope}
            />
          </Form.Item>
        </Form>
      </Modal>

      {createdToken && (
        <Modal
          open
          title={t('pages.settings.security.apiTokenCreatedTitle') || 'Token created'}
          okText={t('done')}
          onOk={() => setCreatedToken(null)}
          onCancel={() => setCreatedToken(null)}
          cancelButtonProps={{ style: { display: 'none' } }}
        >
          <p className="api-token-created-notice">
            {t('pages.settings.security.apiTokenCreatedNotice') ||
              'Copy this token now. For security it is not stored in readable form and will not be shown again.'}
          </p>
          <div className="api-token-value-wrap">
            <code className="api-token-value">{createdToken.token}</code>
            <Button size="small" type="primary" onClick={() => copyText(createdToken.token)}>
              {t('copy')}
            </Button>
          </div>
          <TokenQr token={createdToken.token} scope={scopeMeta[createdToken.scope].label} />
        </Modal>
      )}

      <TwoFactorModal
        open={tfa.open}
        title={tfa.title}
        description={tfa.description}
        token={tfa.token}
        type={tfa.type}
        onConfirm={onTfaConfirm}
        onOpenChange={(open) => setTfa((prev) => ({ ...prev, open }))}
      />
    </>
  );
}

import { useCallback, useEffect, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Button,
  ConfigProvider,
  Form,
  Input,
  Layout,
  Menu,
  Popover,
  Space,
  Spin,
  message,
} from 'antd';
import {
  DesktopOutlined,
  KeyOutlined,
  LockOutlined,
  MoonFilled,
  MoonOutlined,
  SunOutlined,
  TranslationOutlined,
  UserOutlined,
} from '@ant-design/icons';

import { FormProvider, useForm } from 'react-hook-form';
import { HttpUtil, LanguageManager } from '@/utils';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { setMessageInstance } from '@/utils/messageBus';
import SponsorSlot from '@/components/sponsor/SponsorSlot';
import { pauseAnimationsUntilLeave, themeModeKey, useTheme } from '@/hooks/useTheme';
import { LoginFormSchema, TwoFactorCodeSchema, type LoginFormValues } from '@/schemas/login';
import AcceptInvite from './AcceptInvite';
import './LoginPage.css';

type LoginForm = LoginFormValues;

const basePath = window.X_UI_BASE_PATH || '';

export default function LoginPage() {
  const { t } = useTranslation();
  const { mode, isDark, isUltra, cycleTheme: advanceTheme, antdThemeConfig } = useTheme();
  const [messageApi, messageContextHolder] = message.useMessage();

  useEffect(() => {
    setMessageInstance(messageApi);
  }, [messageApi]);

  const [invite, setInvite] = useState(() =>
    new URLSearchParams(location.hash.slice(1)).get('invite'),
  );
  const [optional, setOptional] = useState(false);
  useEffect(() => {
    if (invite) history.replaceState(null, '', location.pathname);
  }, [invite]);
  const [fetched, setFetched] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [twoFactorEnable, setTwoFactorEnable] = useState(false);
  const methods = useForm<LoginForm>({
    defaultValues: { username: '', password: '', twoFactorCode: '' },
  });
  const [lang, setLang] = useState<string>(() => LanguageManager.getLanguage());

  useEffect(() => {
    let cancelled = false;
    (async () => {
      const msg = await HttpUtil.post<{ enabled: boolean; optional: boolean }>(
        '/getTwoFactorEnable?accounts=true',
      );
      if (cancelled) return;
      if (msg.success && msg.obj) {
        setTwoFactorEnable(msg.obj.enabled);
        setOptional(msg.obj.optional);
      }
      setFetched(true);
    })();
    return () => {
      cancelled = true;
    };
  }, []);

  const onSubmit = useCallback(async (values: LoginForm) => {
    setSubmitting(true);
    try {
      const msg = await HttpUtil.post('/login', values);
      if (msg.success) window.location.href = basePath + 'panel/';
    } finally {
      setSubmitting(false);
    }
  }, []);

  const onLangChange = useCallback((next: string) => {
    setLang(next);
    LanguageManager.setLanguage(next);
  }, []);

  const cycleTheme = useCallback(() => {
    pauseAnimationsUntilLeave('login-theme-cycle');
    advanceTheme();
  }, [advanceTheme]);

  const pageClass = useMemo(() => {
    const classes = ['login-app'];
    if (isDark) classes.push('is-dark');
    if (isUltra) classes.push('is-ultra');
    return classes.join(' ');
  }, [isDark, isUltra]);

  const langMenuItems = useMemo(
    () =>
      (LanguageManager.supportedLanguages as { value: string; name: string; icon: string }[]).map(
        (l) => ({
          key: l.value,
          label: (
            <Space size={8}>
              <span aria-hidden="true">{l.icon}</span>
              <span>{l.name}</span>
            </Space>
          ),
        }),
      ),
    [],
  );

  const themeIcon =
    mode === 'system' ? (
      <DesktopOutlined aria-hidden />
    ) : !isDark ? (
      <SunOutlined aria-hidden />
    ) : !isUltra ? (
      <MoonOutlined aria-hidden />
    ) : (
      <MoonFilled aria-hidden />
    );
  const themeLabel = `${t('menu.theme')}: ${t(themeModeKey(mode, isUltra))}`;

  return (
    <ConfigProvider theme={antdThemeConfig}>
      {messageContextHolder}
      <Layout className={pageClass}>
        <Layout.Content className="login-content">
          <div className="login-toolbar">
            <Button
              id="login-theme-cycle"
              shape="circle"
              size="large"
              className="login-toolbar-btn"
              aria-label={themeLabel}
              title={themeLabel}
              icon={themeIcon}
              onClick={cycleTheme}
            />
            <Popover
              rootClassName={isDark ? 'dark' : 'light'}
              placement="bottomRight"
              trigger="click"
              styles={{ content: { padding: 4 } }}
              content={
                <Menu
                  mode="vertical"
                  selectable
                  selectedKeys={[lang]}
                  items={langMenuItems}
                  onClick={({ key }) => onLangChange(key)}
                  style={{ border: 'none', minWidth: 160 }}
                />
              }
            >
              <Button
                shape="circle"
                size="large"
                className="login-toolbar-btn"
                aria-label={t('pages.settings.language')}
                icon={<TranslationOutlined aria-hidden />}
              />
            </Popover>
          </div>

          <div className="login-wrapper">
            {!fetched ? (
              <div className="login-loading">
                <Spin size="large" />
              </div>
            ) : (
              <div className="login-card">
                <div className="brand">
                  <span className="brand-name">3X-UI</span>
                  <span className="brand-accent" aria-hidden="true" />
                </div>
                {invite ? (
                  <AcceptInvite token={invite} onDone={() => setInvite(null)} />
                ) : (
                  <>
                    <h2 className="welcome">
                      <b>{t('pages.login.title')}</b>
                    </h2>

                    <FormProvider {...methods}>
                      <Form
                        layout="vertical"
                        className="login-form"
                        onFinish={methods.handleSubmit(onSubmit)}
                      >
                        <FormField
                          name="username"
                          label={t('username')}
                          rules={{ validate: rhfZodValidate(LoginFormSchema.shape.username) }}
                        >
                          <Input
                            prefix={<UserOutlined aria-hidden />}
                            autoComplete="username"
                            size="large"
                            placeholder={t('username')}
                            autoFocus
                          />
                        </FormField>

                        <FormField
                          name="password"
                          label={t('password')}
                          rules={{ validate: rhfZodValidate(LoginFormSchema.shape.password) }}
                        >
                          <Input.Password
                            prefix={<LockOutlined aria-hidden />}
                            autoComplete="current-password"
                            size="large"
                            placeholder={t('password')}
                          />
                        </FormField>

                        {twoFactorEnable && (
                          <FormField
                            name="twoFactorCode"
                            label={optional ? t('adminInvites.otp') : t('twoFactorCode')}
                            rules={
                              optional
                                ? undefined
                                : { validate: rhfZodValidate(TwoFactorCodeSchema) }
                            }
                          >
                            <Input
                              prefix={<KeyOutlined aria-hidden />}
                              autoComplete="one-time-code"
                              size="large"
                              placeholder={t('twoFactorCode')}
                            />
                          </FormField>
                        )}

                        <Form.Item className="submit-row">
                          <Button
                            type="primary"
                            htmlType="submit"
                            loading={submitting}
                            size="large"
                            block
                          >
                            {t('login')}
                          </Button>
                        </Form.Item>
                      </Form>
                    </FormProvider>
                    <SponsorSlot slot="login" variant="compact" className="login-sponsor" />
                  </>
                )}
              </div>
            )}
          </div>
        </Layout.Content>
      </Layout>
    </ConfigProvider>
  );
}

import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Flex, Form, Input, Modal, Tag, Typography } from 'antd';
import { TeamOutlined, UserAddOutlined } from '@ant-design/icons';
import { FormProvider, useForm } from 'react-hook-form';
import { z } from 'zod';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { LoginFormSchema, TotpCodeSchema } from '@/schemas/login';
import { HttpUtil } from '@/utils';

const member = z.object({ email: z.string(), pending: z.boolean() });
const access = z.object({ ready: z.boolean(), admins: z.array(member) });
const address = z.email('adminInvites.email').max(254, 'adminInvites.email');

export default function AdminInvites({ twoFactor }: { twoFactor: boolean }) {
  const { t } = useTranslation();
  const [data, setData] = useState<z.infer<typeof access>>();
  const [revision, refresh] = useState(0);
  const [selected, select] = useState<z.infer<typeof member> | 'new'>();
  const form = useForm({ defaultValues: { email: '', password: '', twoFactorCode: '' } });
  useEffect(() => {
    let active = true;
    void HttpUtil.post('/invites/list').then((result) => {
      const parsed = access.safeParse(result.obj);
      if (active && result.success && parsed.success) setData(parsed.data);
    });
    return () => {
      active = false;
    };
  }, [revision]);
  if (!data) return null;
  const adding = selected === 'new';
  const busy = form.formState.isSubmitting;
  function close() {
    select(undefined);
    form.reset();
  }
  const submit = form.handleSubmit(async (fields) => {
    if (!selected) return;
    const result =
      selected === 'new'
        ? await HttpUtil.post('/invites/create', fields)
        : await HttpUtil.post('/invites/revoke', { ...fields, ...selected });
    if (result.success) {
      close();
      refresh((n) => n + 1);
    }
  });
  return (
    <section className="admin-invites">
      <Flex align="center" justify="space-between" gap={12} wrap>
        <Flex align="center" gap={12} style={{ flex: '1 1 270px' }}>
          <TeamOutlined className="admin-invite-icon" aria-hidden />
          <div>
            <Typography.Text strong>{t('adminInvites.title')}</Typography.Text>
            <div>
              <Typography.Text type="secondary">
                {data.ready ? t('adminInvites.hint') : t('adminInvites.setup')}
              </Typography.Text>
            </div>
          </div>
        </Flex>
        <Button
          type="primary"
          icon={<UserAddOutlined aria-hidden />}
          disabled={!data.ready}
          onClick={() => select('new')}
        >
          {t('adminInvites.add')}
        </Button>
      </Flex>
      {data.admins.map((item) => (
        <Flex
          className="admin-invite-row"
          key={item.email}
          justify="space-between"
          align="center"
          wrap
          gap={8}
        >
          <Flex align="center" gap={10} wrap>
            <bdi>{item.email}</bdi>
            <Tag color={item.pending ? 'gold' : 'green'}>
              {item.pending ? t('adminInvites.pending') : t('adminInvites.active')}
            </Tag>
          </Flex>
          <Button danger type="text" onClick={() => select(item)}>
            {t('adminInvites.revoke')}
          </Button>
        </Flex>
      ))}
      <Modal
        title={adding ? t('adminInvites.add') : t('adminInvites.revoke')}
        open={!!selected}
        onCancel={close}
        destroyOnHidden
        keyboard={!busy}
        mask={{ closable: !busy }}
        closable={!busy}
        cancelButtonProps={{ disabled: busy }}
        confirmLoading={busy}
        okText={adding ? t('adminInvites.add') : t('adminInvites.revoke')}
        okButtonProps={{ danger: !adding }}
        onOk={() => void submit()}
      >
        <FormProvider {...form}>
          <Form layout="vertical" onFinish={submit}>
            {adding ? (
              <>
                <Typography.Paragraph type="secondary">
                  {t('adminInvites.hint')}
                </Typography.Paragraph>
                <FormField
                  name="email"
                  label={t('adminInvites.email')}
                  rules={{ validate: rhfZodValidate(address) }}
                >
                  <Input
                    autoFocus
                    type="email"
                    autoComplete="off"
                    dir="ltr"
                    placeholder="admin@example.com"
                  />
                </FormField>
              </>
            ) : (
              <Typography.Paragraph strong>
                <bdi>{selected?.email}</bdi>
              </Typography.Paragraph>
            )}
            <FormField
              name="password"
              label={t('pages.settings.currentPassword')}
              rules={{ validate: rhfZodValidate(LoginFormSchema.shape.password) }}
            >
              <Input.Password autoComplete="current-password" />
            </FormField>
            {twoFactor && (
              <FormField
                name="twoFactorCode"
                label={t('twoFactorCode')}
                rules={{ validate: rhfZodValidate(TotpCodeSchema) }}
              >
                <Input inputMode="numeric" maxLength={6} autoComplete="one-time-code" />
              </FormField>
            )}
            <button type="submit" hidden disabled={busy}>
              {t('confirm')}
            </button>
          </Form>
        </FormProvider>
      </Modal>
    </section>
  );
}

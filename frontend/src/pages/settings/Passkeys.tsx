import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { FormProvider, useForm } from 'react-hook-form';
import { Button, Flex, Form, Input, Modal, Typography, message } from 'antd';
import { KeyOutlined, PlusOutlined } from '@ant-design/icons';
import { z } from 'zod';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { LoginFormSchema, TotpCodeSchema } from '@/schemas/login';
import { HttpUtil } from '@/utils';
import { registerPasskey, supportsPasskeys } from '@/api/passkeys';

const keySchema = z.object({
  id: z.number(),
  name: z.string(),
  origin: z.string(),
  createdAt: z.number(),
  lastUsed: z.number(),
});
const keyName = z.string().trim().min(1, 'passkeys.name').max(64, 'passkeys.name');

export default function Passkeys({ twoFactor }: { twoFactor: boolean }) {
  const { t, i18n } = useTranslation();
  const [notice, holder] = message.useMessage();
  const [selected, select] = useState<z.infer<typeof keySchema> | 'add'>();
  const form = useForm({ defaultValues: { name: '', password: '', twoFactorCode: '' } });
  const [data, setData] = useState<z.infer<typeof keySchema>[]>([]);
  const [revision, refresh] = useState(0);
  useEffect(() => {
    let active = true;
    void HttpUtil.post('/passkeys/list').then((result) => {
      const keys = keySchema.array().safeParse(result.obj);
      if (active && result.success && keys.success) setData(keys.data);
    });
    return () => {
      active = false;
    };
  }, [revision]);
  const adding = selected === 'add';
  const busy = form.formState.isSubmitting;
  function close() {
    select(undefined);
    form.reset();
  }
  const submit = form.handleSubmit(async (fields) => {
    if (!selected) return;
    try {
      const ok =
        selected === 'add'
          ? await registerPasskey(fields)
          : (await HttpUtil.post('/passkeys/revoke', { ...fields, id: selected.id })).success;
      if (ok) {
        close();
        refresh((n) => n + 1);
      }
    } catch (error) {
      if (!(error instanceof DOMException && error.name === 'NotAllowedError'))
        notice.error(t('passkeys.failed'));
    }
  });
  return (
    <section className="account-passkeys">
      {holder}
      <Flex align="center" justify="space-between" gap={12} wrap>
        <Flex gap={12} align="center" style={{ flex: '1 1 270px' }}>
          <KeyOutlined className="account-key-icon" aria-hidden />
          <div>
            <Typography.Text strong>{t('passkeys.title')}</Typography.Text>
            <div>
              <Typography.Text type="secondary">
                {supportsPasskeys ? t('passkeys.hint') : t('passkeys.unsupported')}
              </Typography.Text>
            </div>
          </div>
        </Flex>
        <Button
          type="primary"
          icon={<PlusOutlined aria-hidden />}
          onClick={() => select('add')}
          disabled={!supportsPasskeys}
        >
          {t('passkeys.add')}
        </Button>
      </Flex>
      {data?.map((key) => (
        <Flex
          className="account-key-row"
          key={key.id}
          align="center"
          justify="space-between"
          wrap
          gap={8}
        >
          <div>
            <Typography.Text strong>{key.name}</Typography.Text>
            <div>
              <Typography.Text type="secondary">
                <bdi>{key.origin}</bdi> ·{' '}
                {new Date(key.createdAt * 1000).toLocaleDateString(i18n.language)}
              </Typography.Text>
            </div>
          </div>
          <Button danger type="text" onClick={() => select(key)}>
            {t('passkeys.revoke')}
          </Button>
        </Flex>
      ))}
      <Modal
        title={adding ? t('passkeys.add') : t('passkeys.revoke')}
        open={!!selected}
        onCancel={close}
        destroyOnHidden
        closable={!busy}
        mask={{ closable: !busy }}
        keyboard={!busy}
        okText={adding ? t('passkeys.add') : t('passkeys.revoke')}
        okButtonProps={{ danger: !adding }}
        cancelButtonProps={{ disabled: busy }}
        confirmLoading={busy}
        onOk={() => void submit()}
      >
        <FormProvider {...form}>
          <Form layout="vertical" onFinish={submit}>
            {adding ? (
              <FormField
                name="name"
                label={t('passkeys.name')}
                rules={{ validate: rhfZodValidate(keyName) }}
              >
                <Input maxLength={64} autoComplete="off" autoFocus />
              </FormField>
            ) : (
              <Typography.Paragraph strong>{selected?.name}</Typography.Paragraph>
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
                <Input autoComplete="one-time-code" inputMode="numeric" maxLength={6} />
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

import { useTranslation } from 'react-i18next';
import { Button, Form, Input, Typography } from 'antd';
import { FormProvider, useForm } from 'react-hook-form';
import { z } from 'zod';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { HttpUtil } from '@/utils';

const passwordSchema = z.string().refine((value) => {
  const size = new TextEncoder().encode(value).length;
  return value.trim() !== '' && size >= 12 && size <= 72;
}, 'adminInvites.password');

export default function AcceptInvite({ token, onDone }: { token: string; onDone: () => void }) {
  const { t } = useTranslation();
  const form = useForm({ defaultValues: { password: '' } });
  const submit = form.handleSubmit(async (values) => {
    const result = await HttpUtil.post('/invites/accept', { ...values, token });
    if (result.success) {
      form.reset();
      onDone();
    }
  });
  return (
    <>
      <h2 className="welcome">{t('adminInvites.accept')}</h2>
      <Typography.Paragraph>{t('adminInvites.mail')}</Typography.Paragraph>
      <FormProvider {...form}>
        <Form layout="vertical" className="login-form" onFinish={submit}>
          <FormField
            name="password"
            label={t('pages.settings.newPassword')}
            extra={t('adminInvites.password')}
            rules={{ validate: rhfZodValidate(passwordSchema) }}
          >
            <Input.Password autoComplete="new-password" size="large" autoFocus />
          </FormField>
          <Button
            size="large"
            block
            type="primary"
            htmlType="submit"
            loading={form.formState.isSubmitting}
          >
            {t('adminInvites.accept')}
          </Button>
          <Button block type="link" onClick={onDone}>
            {t('cancel')}
          </Button>
        </Form>
      </FormProvider>
    </>
  );
}

import { useState } from 'react';
import { FormProvider, useForm, useWatch } from 'react-hook-form';
import { useTranslation } from 'react-i18next';
import { Button, Col, Form, InputNumber, Modal, Row, Space, Switch, Tooltip } from 'antd';
import { SettingOutlined } from '@ant-design/icons';

import {
  type OutboundTrafficCheck,
  useSaveOutboundTrafficCheck,
} from '@/api/outboundTrafficChecks';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import TrafficStatus from '@/pages/nodes/TrafficStatus';
import { NodeFormSchema, type NodeFormValues, transferDefaults } from '@/schemas/node';

type FormValues = Pick<
  NodeFormValues,
  'monitorTraffic' | 'trafficCheckInterval' | 'trafficFailureThreshold'
>;

function TransferSettings({ check, close }: { check: OutboundTrafficCheck; close: () => void }) {
  const { t } = useTranslation();
  const save = useSaveOutboundTrafficCheck();
  const methods = useForm<FormValues>({
    defaultValues: {
      monitorTraffic: !!check.trafficCheckInterval,
      trafficCheckInterval: check.trafficCheckInterval || transferDefaults.trafficCheckInterval,
      trafficFailureThreshold:
        check.trafficFailureThreshold || transferDefaults.trafficFailureThreshold,
    },
  });
  const enabled = useWatch({ control: methods.control, name: 'monitorTraffic' });
  const submit = methods.handleSubmit((values) => {
    save.mutate(
      {
        tag: check.tag,
        trafficCheckInterval: values.monitorTraffic ? values.trafficCheckInterval : 0,
        trafficFailureThreshold: values.trafficFailureThreshold,
      },
      { onSuccess: close },
    );
  });
  return (
    <Modal
      open
      title={
        <>
          {t('pages.nodes.trafficMonitor.title')} · <bdi>{check.tag}</bdi>
        </>
      }
      onCancel={close}
      onOk={() => void submit()}
      okText={t('save')}
      cancelText={t('cancel')}
      confirmLoading={save.isPending}
    >
      <FormProvider {...methods}>
        <Form layout="vertical" component={false}>
          <FormField
            name="monitorTraffic"
            label={t('pages.nodes.trafficMonitor.enable')}
            valueProp="checked"
            extra={t('pages.xray.transferHint')}
            onAfterChange={(value) => {
              if (!value) {
                methods.resetField('trafficCheckInterval');
                methods.resetField('trafficFailureThreshold');
              }
            }}
          >
            <Switch />
          </FormField>
          {enabled && (
            <Row gutter={16}>
              <Col xs={24} md={12}>
                <FormField
                  name="trafficCheckInterval"
                  label={t('pages.nodes.trafficMonitor.interval')}
                  rules={{ validate: rhfZodValidate(NodeFormSchema.shape.trafficCheckInterval) }}
                >
                  <InputNumber min={60} max={3600} precision={0} style={{ width: '100%' }} />
                </FormField>
              </Col>
              <Col xs={24} md={12}>
                <FormField
                  name="trafficFailureThreshold"
                  label={t('pages.nodes.trafficMonitor.threshold')}
                  rules={{ validate: rhfZodValidate(NodeFormSchema.shape.trafficFailureThreshold) }}
                >
                  <InputNumber min={1} max={10} precision={0} style={{ width: '100%' }} />
                </FormField>
              </Col>
            </Row>
          )}
        </Form>
      </FormProvider>
    </Modal>
  );
}

export default function OutboundTransfer({ check }: { check: OutboundTrafficCheck }) {
  const [open, setOpen] = useState(false);
  const { t } = useTranslation();
  const label = t('pages.nodes.trafficMonitor.title');
  return (
    <Space size={4} wrap>
      {(!!check.trafficCheckInterval || check.managedByNode) && (
        <TrafficStatus
          tag={check.tag}
          interval={check.trafficCheckInterval}
          threshold={check.trafficFailureThreshold}
          result={check.trafficCheck}
          managedByNode={check.managedByNode}
          outbound
        />
      )}
      {!check.managedByNode && (
        <Tooltip title={t('pages.nodes.trafficMonitor.enable')}>
          <Button
            size="small"
            type="text"
            aria-label={t('edit') + ' · ' + label + ' · ' + check.tag}
            icon={<SettingOutlined aria-hidden />}
            onClick={() => setOpen(true)}
          >
            {!check.trafficCheckInterval && label}
          </Button>
        </Tooltip>
      )}
      {open && !check.managedByNode && (
        <TransferSettings check={check} close={() => setOpen(false)} />
      )}
    </Space>
  );
}

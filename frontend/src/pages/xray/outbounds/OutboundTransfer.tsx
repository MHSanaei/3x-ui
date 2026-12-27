import { useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { FormProvider, useForm, useWatch } from 'react-hook-form';
import { useTranslation } from 'react-i18next';
import { Button, Col, Form, InputNumber, Modal, Row, Switch, Tooltip } from 'antd';
import { SettingOutlined } from '@ant-design/icons';

import {
  type OutboundTrafficCheck,
  useSaveOutboundTrafficCheck,
} from '@/api/outboundTrafficChecks';
import { keys } from '@/api/queryKeys';
import { useNodeMutations } from '@/api/queries/useNodeMutations';
import { fetchNodes, type NodeRecord } from '@/api/queries/useNodesQuery';
import NodeFormModal from '@/pages/nodes/NodeFormModal';
import { getMessage } from '@/utils/messageBus';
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

function ManagedSettings({ node, close }: { node: NodeRecord; close: () => void }) {
  const { testConnection, fetchFingerprint, fetchInbounds, update } = useNodeMutations();
  return (
    <NodeFormModal
      open
      focusTransfer
      mode="edit"
      node={node}
      testConnection={testConnection}
      fetchFingerprint={fetchFingerprint}
      fetchInbounds={fetchInbounds}
      save={(payload) => update(node.id, payload)}
      onOpenChange={close}
    />
  );
}

export default function OutboundTransfer({ check }: { check: OutboundTrafficCheck }) {
  const [open, setOpen] = useState(false);
  const [loading, setLoading] = useState(false);
  const [owner, setOwner] = useState<NodeRecord>();
  const client = useQueryClient();
  const { t } = useTranslation();
  const label = t('pages.nodes.trafficMonitor.title');
  async function edit() {
    if (!check.managedByNode) {
      setOpen(true);
      return;
    }
    setLoading(true);
    try {
      const nodes = await client.fetchQuery({
        queryKey: keys.nodes.list(),
        queryFn: fetchNodes,
        staleTime: 0,
      });
      // Older panels omit nodeId. Only a single direct owner can safely be inferred by tag.
      const candidates = nodes.filter(
        (node) =>
          !node.transitive &&
          node.trafficCheckInterval &&
          node.trafficProbeTag === check.tag &&
          (check.nodeId === undefined || node.id === check.nodeId),
      );
      if (candidates.length === 1) {
        setOwner(candidates[0]);
        return;
      }
      void client.invalidateQueries({ queryKey: keys.xray.trafficChecks() });
    } catch {
      // Loading the owner must never fall back to a separate outbound schedule.
    } finally {
      setLoading(false);
    }
    getMessage().error(t('pages.nodes.toasts.obtain'));
  }
  return (
    <div className="outbound-transfer">
      <TrafficStatus
        tag={check.tag}
        interval={check.trafficCheckInterval}
        threshold={check.trafficFailureThreshold}
        result={check.trafficCheck}
        managedByNode={check.managedByNode}
        outbound
      />
      <Tooltip
        title={
          check.managedByNode ? t('pages.nodes.editNode') : t('pages.nodes.trafficMonitor.enable')
        }
      >
        <Button
          size="small"
          type="text"
          loading={loading}
          aria-label={t('edit') + ' · ' + label + ' · ' + check.tag}
          icon={<SettingOutlined aria-hidden />}
          onClick={() => void edit()}
        />
      </Tooltip>
      {open && !check.managedByNode && (
        <TransferSettings check={check} close={() => setOpen(false)} />
      )}
      {owner &&
        check.managedByNode &&
        (check.nodeId === undefined || check.nodeId === owner.id) && (
          <ManagedSettings node={owner} close={() => setOwner(undefined)} />
        )}
    </div>
  );
}

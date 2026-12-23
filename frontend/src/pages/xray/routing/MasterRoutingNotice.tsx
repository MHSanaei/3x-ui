import { useTranslation } from 'react-i18next';
import { useQueryClient } from '@tanstack/react-query';
import { Alert, Button, Popconfirm, Space, Tag, Typography } from 'antd';

import { keys } from '@/api/queryKeys';
import { useMasterRouting } from '@/api/queries/useMasterRouting';
import { lostRuleTarget, type OutboundAvailability } from '@/lib/xray/outbound-availability';
import { HttpUtil } from '@/utils';
import type { RoutingRule } from './RuleFormModal';
import LostTargetTag from './LostTargetTag';
import { ruleCriteriaChips, toRuleRow } from './helpers';

// Shows this panel's admin the rules a master panel runs ahead of the local ones.
export default function MasterRoutingNotice({
  availability,
}: {
  availability: OutboundAvailability;
}) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const { data = [], error } = useMasterRouting();

  async function remove(masterGuid: string) {
    const msg = await HttpUtil.post('/panel/api/xray/masterRouting/remove', { masterGuid });
    if (msg.success) await queryClient.invalidateQueries({ queryKey: keys.xray.masterRouting() });
  }

  if (error) {
    return (
      <Alert
        type="warning"
        showIcon
        title={t('pages.xray.masterRouting.title')}
        description={error.message}
      />
    );
  }
  if (data.length === 0) return null;
  return (
    <Space orientation="vertical" size="small" style={{ width: '100%' }}>
      {data.map((master) => (
        <Alert
          key={master.masterGuid}
          type="info"
          showIcon
          title={t('pages.xray.masterRouting.title')}
          description={
            <Space orientation="vertical" size={4}>
              <Typography.Text>{t('pages.xray.masterRouting.desc')}</Typography.Text>
              <Typography.Text code dir="ltr">
                {master.masterGuid}
              </Typography.Text>
              {master.rules.map((rule, index) => (
                <Space key={index} size={4} wrap>
                  {ruleCriteriaChips(toRuleRow(rule as RoutingRule, index)).map((chip) => (
                    <Tag key={chip.label}>
                      {chip.label}: <span dir="ltr">{chip.value}</span>
                    </Tag>
                  ))}
                  <Tag color="blue">
                    <span dir="ltr">{rule.outboundTag || rule.balancerTag}</span>
                  </Tag>
                  <LostTargetTag target={lostRuleTarget(rule, availability)} />
                </Space>
              ))}
            </Space>
          }
          action={
            <Popconfirm
              title={t('pages.xray.masterRouting.removeConfirm')}
              okText={t('remove')}
              cancelText={t('cancel')}
              onConfirm={() => remove(master.masterGuid)}
            >
              <Button size="small" danger>
                {t('remove')}
              </Button>
            </Popconfirm>
          }
        />
      ))}
    </Space>
  );
}

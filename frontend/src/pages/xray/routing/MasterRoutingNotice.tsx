import { useTranslation } from 'react-i18next';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Alert, Button, Popconfirm, Space, Tag, Typography } from 'antd';
import { z } from 'zod';

import { keys } from '@/api/queryKeys';
import { MasterRoutingSchema } from '@/generated/zod';
import { HttpUtil } from '@/utils';
import type { RoutingRule } from './RuleFormModal';
import { ruleCriteriaChips, toRuleRow } from './helpers';

interface MasterRules {
  masterGuid: string;
  rules: RoutingRule[];
}

async function fetchMasterRouting(): Promise<MasterRules[]> {
  const msg = await HttpUtil.get('/panel/api/xray/masterRouting', undefined, { silent: true });
  if (!msg.success) throw new Error(msg.msg || 'request failed');
  if (msg.obj == null) return [];
  return z
    .array(MasterRoutingSchema)
    .parse(msg.obj)
    .map((row) => ({ masterGuid: row.masterGuid, rules: JSON.parse(row.rules) as RoutingRule[] }));
}

// Shows this panel's admin the rules a master panel runs ahead of the local ones.
export default function MasterRoutingNotice() {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const { data = [], error } = useQuery({
    queryKey: keys.xray.masterRouting(),
    queryFn: fetchMasterRouting,
  });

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
                  {ruleCriteriaChips(toRuleRow(rule, index)).map((chip) => (
                    <Tag key={chip.label}>
                      {chip.label}: <span dir="ltr">{chip.value}</span>
                    </Tag>
                  ))}
                  <Tag color="blue">
                    <span dir="ltr">{rule.outboundTag || rule.balancerTag}</span>
                  </Tag>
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

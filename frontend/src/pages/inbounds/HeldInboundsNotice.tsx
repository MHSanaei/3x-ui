import { useTranslation } from 'react-i18next';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Alert, Button, Col, Popconfirm, Space } from 'antd';
import { z } from 'zod';

import { keys } from '@/api/queryKeys';
import { HeldInboundSchema } from '@/generated/zod';
import { useDatepicker } from '@/hooks/useDatepicker';
import { HttpUtil, IntlUtil } from '@/utils';

async function fetchHeldInbounds() {
  const msg = await HttpUtil.get('/panel/api/inbounds/move/held', undefined, { silent: true });
  if (!msg.success) throw new Error(msg.msg || 'request failed');
  return z.array(HeldInboundSchema).parse(msg.obj ?? []);
}

// An inbound another panel was moving refuses every change here; its panel may be gone for good.
export default function HeldInboundsNotice() {
  const { t } = useTranslation();
  const { datepicker } = useDatepicker();
  const queryClient = useQueryClient();
  const { data = [] } = useQuery({ queryKey: keys.inbounds.held(), queryFn: fetchHeldInbounds });

  async function release(operationId: string) {
    const msg = await HttpUtil.post(`/panel/api/inbounds/move/operation/${operationId}/abandon`);
    if (msg.success) await queryClient.invalidateQueries({ queryKey: keys.inbounds.held() });
  }

  if (data.length === 0) return null;
  return (
    <Col span={24}>
      <Space orientation="vertical" size="small" style={{ width: '100%' }}>
        {data.map((held) => (
          <Alert
            key={held.operationId + held.role}
            type="warning"
            showIcon
            title={t('pages.inbounds.move.held', {
              name: held.remark || held.tag,
              time: IntlUtil.formatDate(held.since, datepicker),
            })}
            action={
              <Popconfirm
                title={t('pages.inbounds.move.releaseConfirm')}
                okText={t('pages.inbounds.move.release')}
                cancelText={t('cancel')}
                onConfirm={() => release(held.operationId)}
              >
                <Button size="small" danger>
                  {t('pages.inbounds.move.release')}
                </Button>
              </Popconfirm>
            }
          />
        ))}
      </Space>
    </Col>
  );
}

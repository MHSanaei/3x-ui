import { useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import type { TFunction } from 'i18next';
import { Alert, Space, Spin, Typography } from 'antd';

import { HttpUtil } from '@/utils';
import type { InboundTagChangeCheck } from '@/generated/types';

interface InboundTagPreviewProps {
  inboundId: number;
  originalTag: string;
  tag: string;
}

const DEBOUNCE_MS = 400;

interface BoundCheck {
  sequence: number;
  inboundId: number;
  input: string;
  check?: InboundTagChangeCheck;
  error?: string;
}

function reasonLabel(reason: string, t: TFunction): string {
  switch (reason) {
    case 'too-long':
      return t('pages.inbounds.changeIdReasonTooLong', { max: 128 });
    case 'in-use':
      return t('pages.inbounds.changeIdReasonInUse');
    default:
      return reason || t('somethingWentWrong');
  }
}

// Advisory only: the normal inbound save still performs validation and repair.
export default function InboundTagPreview({ inboundId, originalTag, tag }: InboundTagPreviewProps) {
  const { t } = useTranslation();
  const hasOriginal = originalTag !== '';
  const automatic = hasOriginal && tag === '';
  const unchanged = hasOriginal && tag === originalTag;
  const eligible = inboundId > 0 && hasOriginal && !automatic && !unchanged;
  const [remote, setRemote] = useState<BoundCheck | null>(null);
  const [pending, setPending] = useState<BoundCheck | null>(null);
  const sequence = useRef(0);

  useEffect(() => {
    if (!eligible) return;
    const controller = new AbortController();
    const seq = ++sequence.current;
    const timer = window.setTimeout(async () => {
      if (controller.signal.aborted) return;
      setPending({ sequence: seq, inboundId, input: tag });
      const response = await HttpUtil.post<InboundTagChangeCheck>(
        '/panel/api/inbounds/checkTag',
        { inboundId, newTag: tag },
        { silent: true, signal: controller.signal },
      );
      if (controller.signal.aborted) return;
      setPending((previous) => (previous && previous.sequence === seq ? null : previous));
      setRemote((previous) =>
        previous && previous.sequence > seq
          ? previous
          : {
              sequence: seq,
              inboundId,
              input: tag,
              ...(response?.success && response.obj
                ? { check: response.obj }
                : { error: response?.msg || t('somethingWentWrong') }),
            },
      );
    }, DEBOUNCE_MS);
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [eligible, inboundId, tag, t]);

  if (!hasOriginal) return null;

  const checking = pending !== null && pending.inboundId === inboundId && pending.input === tag;
  const current =
    remote !== null && remote.inboundId === inboundId && remote.input === tag ? remote : null;
  const check = unchanged
    ? { unchanged: true, valid: true, reason: '', routingRefs: 0, loopbackRefs: 0 }
    : current?.check;

  let alert = null;
  if (automatic) {
    alert = <Alert type="info" showIcon title={t('pages.inbounds.changeIdAuto')} />;
  } else if (unchanged) {
    alert = <Alert type="info" showIcon title={t('pages.inbounds.changeIdUnchanged')} />;
  } else if (current?.error) {
    alert = (
      <Alert
        type="error"
        showIcon
        title={t('pages.inbounds.changeIdCheckFailed', { reason: current.error })}
      />
    );
  } else if (check && !check.valid) {
    alert = (
      <Alert
        type="error"
        showIcon
        title={t('pages.inbounds.changeIdInvalid', { reason: reasonLabel(check.reason, t) })}
      />
    );
  } else if (check?.valid) {
    const impacts: string[] = [];
    if (check.routingRefs > 0) {
      impacts.push(t('pages.inbounds.changeIdRoutingRefs', { count: check.routingRefs }));
    }
    if (check.loopbackRefs > 0) {
      impacts.push(t('pages.inbounds.changeIdLoopbackRefs', { count: check.loopbackRefs }));
    }
    alert = (
      <Alert
        type="info"
        showIcon
        title={
          impacts.length > 0 ? (
            <Space orientation="vertical" size={2}>
              {impacts.map((line) => (
                <Typography.Text key={line}>{line}</Typography.Text>
              ))}
            </Space>
          ) : (
            t('pages.inbounds.changeIdValid')
          )
        }
      />
    );
  }

  return (
    <div className="inbound-tag-preview">
      <Typography.Text type="secondary">{t('pages.inbounds.changeIdDesc')}</Typography.Text>
      {checking && <Spin size="small" />}
      {alert}
    </div>
  );
}

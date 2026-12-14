import { useEffect, useState } from 'react';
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

interface RemoteCheckState {
  checking: boolean;
  check?: InboundTagChangeCheck;
  failed?: boolean;
  errorMsg?: string;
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

// Mounted per (inboundId, originalTag, tag) session so stale spinners and late responses cannot leak.
function InboundTagRemoteCheck({ inboundId, tag }: { inboundId: number; tag: string }) {
  const { t } = useTranslation();
  const [state, setState] = useState<RemoteCheckState>({ checking: false });

  useEffect(() => {
    const controller = new AbortController();
    const timer = window.setTimeout(async () => {
      if (controller.signal.aborted) return;
      setState({ checking: true });
      try {
        const response = await HttpUtil.post<InboundTagChangeCheck>(
          '/panel/api/inbounds/checkTag',
          { inboundId, newTag: tag },
          { silent: true, signal: controller.signal },
        );
        if (controller.signal.aborted) return;
        setState(
          response?.success && response.obj
            ? { checking: false, check: response.obj }
            : { checking: false, failed: true, errorMsg: response?.msg || '' },
        );
      } catch (err) {
        if (controller.signal.aborted) return;
        setState({
          checking: false,
          failed: true,
          errorMsg: err instanceof Error ? err.message : '',
        });
      }
    }, DEBOUNCE_MS);
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [inboundId, tag]);

  let alert = null;
  if (state.failed) {
    alert = (
      <Alert
        type="error"
        showIcon
        title={t('pages.inbounds.changeIdCheckFailed', {
          reason: state.errorMsg || t('somethingWentWrong'),
        })}
      />
    );
  } else if (state.check && !state.check.valid) {
    alert = (
      <Alert
        type="error"
        showIcon
        title={t('pages.inbounds.changeIdInvalid', {
          reason: reasonLabel(state.check.reason, t),
        })}
      />
    );
  } else if (state.check?.valid) {
    const impacts: string[] = [];
    if (state.check.routingRefs > 0) {
      impacts.push(t('pages.inbounds.changeIdRoutingRefs', { count: state.check.routingRefs }));
    }
    if (state.check.loopbackRefs > 0) {
      impacts.push(t('pages.inbounds.changeIdLoopbackRefs', { count: state.check.loopbackRefs }));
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
    <>
      {state.checking && <Spin size="small" />}
      {alert}
    </>
  );
}

// Advisory only: normal inbound save remains authoritative and non-blocking.
export default function InboundTagPreview({ inboundId, originalTag, tag }: InboundTagPreviewProps) {
  const { t } = useTranslation();
  const hasOriginal = originalTag !== '';
  if (!hasOriginal) return null;

  const automatic = tag === '';
  const unchanged = tag === originalTag;
  const eligible = inboundId > 0 && !automatic && !unchanged;

  return (
    <div className="inbound-tag-preview">
      <Typography.Text type="secondary">{t('pages.inbounds.changeIdDesc')}</Typography.Text>
      {!unchanged && (
        <Alert type="warning" showIcon title={t('pages.inbounds.changeIdRenameWarning')} />
      )}
      {automatic && <Alert type="info" showIcon title={t('pages.inbounds.changeIdAuto')} />}
      {unchanged && <Alert type="info" showIcon title={t('pages.inbounds.changeIdUnchanged')} />}
      {eligible && (
        <InboundTagRemoteCheck
          key={`${inboundId}\0${originalTag}\0${tag}`}
          inboundId={inboundId}
          tag={tag}
        />
      )}
    </div>
  );
}

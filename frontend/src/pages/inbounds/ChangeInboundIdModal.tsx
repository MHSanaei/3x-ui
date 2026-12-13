import { useEffect, useRef, useState, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import type { TFunction } from 'i18next';
import { Alert, Input, Modal, Space, Spin, Typography, message } from 'antd';
import { CheckOutlined } from '@ant-design/icons';

import { HttpUtil } from '@/utils';
import type { DBInbound } from '@/models/dbinbound';
import type { InboundTagChangeCheck } from '@/generated/types';

interface ChangeInboundIdModalProps {
  open: boolean;
  dbInbound: DBInbound | null;
  onClose: () => void;
  onSaved: () => void | Promise<void>;
}

const CHECK_DEBOUNCE_MS = 400;
const MAX_INBOUND_TAG_LENGTH = 128;

interface CheckBinding {
  signature: string;
  inboundId: number;
  originalTag: string;
  input: string;
}

interface RemoteCheck extends CheckBinding {
  check?: InboundTagChangeCheck;
  error?: string;
}

function reasonLabel(reason: string, t: TFunction): string {
  switch (reason) {
    case 'blank':
      return t('pages.inbounds.changeIdReasonBlank');
    case 'too-long':
      return t('pages.inbounds.changeIdReasonTooLong', { max: MAX_INBOUND_TAG_LENGTH });
    case 'in-use':
      return t('pages.inbounds.changeIdReasonInUse');
    case 'node-unsupported':
      return t('pages.inbounds.changeIdNodeUnsupported');
    case 'enabled':
      return t('pages.inbounds.changeIdEnableFirst');
    case 'sidecar-unsupported':
      return t('pages.inbounds.changeIdProtocolUnsupported');
    default:
      return reason || t('somethingWentWrong');
  }
}

// ChangeInboundIdModal previews a tag change before committing it through the
// dedicated local-only rename endpoint.
export default function ChangeInboundIdModal({
  open,
  dbInbound,
  onClose,
  onSaved,
}: ChangeInboundIdModalProps) {
  const { t } = useTranslation();
  const [messageApi, messageContextHolder] = message.useMessage();
  const [newTag, setNewTag] = useState(() => dbInbound?.tag ?? '');
  const [remote, setRemote] = useState<RemoteCheck | null>(null);
  const [pending, setPending] = useState<CheckBinding | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const submitLock = useRef(false);
  const submitRequest = useRef<AbortController | null>(null);
  const activeCheck = useRef<CheckBinding | null>(null);

  const targetId = dbInbound?.id ?? 0;
  const originalTag = dbInbound?.tag ?? '';
  const signature = `${open ? 'open' : 'closed'}:${targetId}:${originalTag}`;
  const trimmed = newTag.trim();

  // Reset synchronously when the dialog opens, closes, or switches inbounds.
  const [session, setSession] = useState(signature);
  if (session !== signature) {
    setSession(signature);
    setNewTag(originalTag);
    setRemote(null);
    setPending(null);
    setSubmitting(false);
  }

  const localCheck: InboundTagChangeCheck | null =
    !open || !dbInbound
      ? null
      : trimmed === ''
        ? {
            unchanged: false,
            valid: false,
            reason: 'blank',
            routingRefs: 0,
            loopbackRefs: 0,
          }
        : trimmed === originalTag
          ? {
              unchanged: true,
              valid: true,
              reason: '',
              routingRefs: 0,
              loopbackRefs: 0,
            }
          : null;

  const boundRemote =
    remote &&
    remote.signature === signature &&
    remote.inboundId === targetId &&
    remote.originalTag === originalTag &&
    remote.input === trimmed
      ? remote
      : null;
  const checking =
    pending !== null &&
    pending.signature === signature &&
    pending.inboundId === targetId &&
    pending.originalTag === originalTag &&
    pending.input === trimmed;
  const check = localCheck ?? boundRemote?.check ?? null;
  const checkError = boundRemote?.error ?? '';
  const canApply =
    open &&
    !!dbInbound &&
    !submitting &&
    !checking &&
    checkError === '' &&
    trimmed !== '' &&
    trimmed !== originalTag &&
    check?.valid === true &&
    check.unchanged === false;

  useEffect(() => {
    return () => {
      submitRequest.current?.abort();
      submitRequest.current = null;
      submitLock.current = false;
    };
  }, [signature]);

  useEffect(() => {
    if (!open || targetId <= 0 || trimmed === '' || trimmed === originalTag) return;
    const controller = new AbortController();
    const binding: CheckBinding = {
      signature,
      inboundId: targetId,
      originalTag,
      input: trimmed,
    };
    activeCheck.current = binding;
    const timer = window.setTimeout(async () => {
      if (controller.signal.aborted || activeCheck.current !== binding) return;
      setPending(binding);
      setRemote(null);
      const response = await HttpUtil.post<InboundTagChangeCheck>(
        '/panel/api/inbounds/checkTag',
        { inboundId: targetId, newTag: trimmed },
        { silent: true, signal: controller.signal },
      );
      if (controller.signal.aborted || activeCheck.current !== binding) return;
      setPending((previous) =>
        previous &&
        previous.signature === binding.signature &&
        previous.inboundId === binding.inboundId &&
        previous.originalTag === binding.originalTag &&
        previous.input === binding.input
          ? null
          : previous,
      );
      setRemote({
        ...binding,
        ...(response?.success && response.obj
          ? { check: response.obj }
          : { error: response?.msg || t('somethingWentWrong') }),
      });
    }, CHECK_DEBOUNCE_MS);
    return () => {
      controller.abort();
      window.clearTimeout(timer);
      if (activeCheck.current === binding) activeCheck.current = null;
    };
  }, [open, signature, targetId, originalTag, trimmed, t]);

  async function apply() {
    if (!dbInbound || !canApply || submitLock.current) return;
    submitLock.current = true;
    setSubmitting(true);
    const controller = new AbortController();
    submitRequest.current = controller;
    try {
      const response = await HttpUtil.post(
        `/panel/api/inbounds/changeTag/${dbInbound.id}`,
        { expectedOldTag: originalTag, newTag: trimmed },
        { silent: true, signal: controller.signal },
      );
      if (controller.signal.aborted) return;
      if (!response?.success) {
        messageApi.error(
          t('pages.inbounds.toasts.changeIdFailed', {
            reason: response?.msg || t('somethingWentWrong'),
          }),
        );
        return;
      }
      messageApi.success(t('pages.inbounds.toasts.changeIdSuccess'));
      try {
        await onSaved();
      } catch {
        /* refresh is best-effort after the committed rename */
      }
      if (controller.signal.aborted || submitRequest.current !== controller) return;
      onClose();
    } finally {
      if (submitRequest.current === controller) {
        submitRequest.current = null;
        submitLock.current = false;
        setSubmitting(false);
      }
    }
  }

  let alert: ReactNode = null;
  if (checkError) {
    alert = (
      <Alert
        type="error"
        showIcon
        title={t('pages.inbounds.changeIdCheckFailed', { reason: checkError })}
      />
    );
  } else if (check?.reason === 'node-unsupported') {
    alert = <Alert type="warning" showIcon title={t('pages.inbounds.changeIdNodeUnsupported')} />;
  } else if (check && !check.valid) {
    alert = (
      <Alert
        type="error"
        showIcon
        title={t('pages.inbounds.changeIdInvalid', {
          reason: reasonLabel(check.reason, t),
        })}
      />
    );
  } else if (check?.unchanged) {
    alert = <Alert type="info" showIcon title={t('pages.inbounds.changeIdUnchanged')} />;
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
        type="success"
        showIcon
        title={
          impacts.length > 0 ? (
            <Space direction="vertical" size={2}>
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
      {messageContextHolder}
      <Modal
        open={open}
        title={t('pages.inbounds.changeIdTitle', { tag: originalTag })}
        okText={t('pages.inbounds.changeIdApply')}
        cancelText={t('cancel')}
        okButtonProps={{
          disabled: !canApply,
          loading: submitting,
          icon: <CheckOutlined aria-hidden />,
        }}
        cancelButtonProps={{ disabled: submitting }}
        closable={!submitting}
        mask={{ closable: !submitting }}
        keyboard={!submitting}
        onCancel={() => {
          if (!submitting) onClose();
        }}
        onOk={() => void apply()}
        destroyOnHidden
      >
        <Typography.Paragraph type="secondary">
          {t('pages.inbounds.changeIdDesc')}
        </Typography.Paragraph>
        <Input
          aria-label={t('pages.inbounds.changeIdLabel')}
          value={newTag}
          disabled={submitting}
          onChange={(event) => {
            const value = event.target.value;
            if (value.trim() !== trimmed) {
              setRemote(null);
              setPending(null);
            }
            setNewTag(value);
          }}
          autoFocus
          maxLength={MAX_INBOUND_TAG_LENGTH}
          onPressEnter={() => {
            if (canApply) void apply();
          }}
          suffix={checking ? <Spin size="small" /> : undefined}
        />
        {alert}
      </Modal>
    </>
  );
}

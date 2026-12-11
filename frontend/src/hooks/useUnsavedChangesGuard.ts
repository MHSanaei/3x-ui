import { createElement, Fragment, useCallback, useEffect } from 'react';
import { useTranslation } from 'react-i18next';
import { type BlockerFunction, useBlocker } from 'react-router';
import { Modal } from 'antd';

import { PANEL_SESSION_END_EVENT } from '@/api/inboundInvalidation';

export type NavigationPredicate = BlockerFunction;

export interface UnsavedChangesGuardOptions {
  dirty: boolean;
  shouldBlock?: NavigationPredicate;
}

const defaultShouldBlock: NavigationPredicate = ({ currentLocation, nextLocation }) =>
  currentLocation.pathname !== nextLocation.pathname;

export function useUnsavedChangesGuard({
  dirty,
  shouldBlock = defaultShouldBlock,
}: UnsavedChangesGuardOptions) {
  const { t } = useTranslation();
  const [modal, modalContextHolder] = Modal.useModal();

  const blockerFn = useCallback<BlockerFunction>(
    (args) => dirty && shouldBlock(args),
    [dirty, shouldBlock],
  );
  const blocker = useBlocker(blockerFn);

  useEffect(() => {
    if (!dirty) return;
    const onBeforeUnload = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = '';
    };
    const onSessionEnd = () => {
      window.removeEventListener('beforeunload', onBeforeUnload);
    };
    window.addEventListener('beforeunload', onBeforeUnload);
    window.addEventListener(PANEL_SESSION_END_EVENT, onSessionEnd);
    return () => {
      window.removeEventListener('beforeunload', onBeforeUnload);
      window.removeEventListener(PANEL_SESSION_END_EVENT, onSessionEnd);
    };
  }, [dirty]);

  useEffect(() => {
    if (blocker.state !== 'blocked') return;
    if (!dirty) {
      blocker.reset();
      return;
    }

    // Track effect liveness so StrictMode cleanup or destroy() cannot call reset().
    let active = true;
    const instance = modal.confirm({
      title: t('unsavedChanges.title'),
      content: t('unsavedChanges.description'),
      okText: t('unsavedChanges.leave'),
      okButtonProps: { danger: true },
      cancelText: t('cancel'),
      onOk: () => {
        if (!active) return;
        active = false;
        blocker.proceed();
      },
      onCancel: () => {
        if (!active) return;
        active = false;
        blocker.reset();
      },
    });

    return () => {
      active = false;
      instance.destroy();
    };
  }, [blocker, dirty, modal, t]);

  return createElement(Fragment, { key: 'unsaved-changes-guard' }, modalContextHolder);
}

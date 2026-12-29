import { createElement, Fragment, useCallback, useEffect, useRef, type ReactElement } from 'react';
import { useTranslation } from 'react-i18next';
import { type BlockerFunction, useBlocker } from 'react-router';
import { Modal } from 'antd';

import { PANEL_SESSION_END_EVENT } from '@/api/inboundInvalidation';

export type NavigationPredicate = BlockerFunction;
export type ConfirmLeaveAction = (action: () => void | Promise<void>) => void;

export interface UnsavedChangesGuardOptions {
  dirty: boolean;
  shouldBlock?: NavigationPredicate;
}

export interface UnsavedChangesGuardResult {
  modalHolder: ReactElement;
  confirmLeave: ConfirmLeaveAction;
}

const defaultShouldBlock: NavigationPredicate = ({ currentLocation, nextLocation }) =>
  currentLocation.pathname !== nextLocation.pathname;

export function useUnsavedChangesGuard({
  dirty,
  shouldBlock = defaultShouldBlock,
}: UnsavedChangesGuardOptions): UnsavedChangesGuardResult {
  const { t } = useTranslation();
  const [modal, modalContextHolder] = Modal.useModal();
  const activeConfirmRef = useRef<{ destroy: () => void } | null>(null);

  const blockerFn = useCallback<BlockerFunction>(
    (args) => dirty && shouldBlock(args),
    [dirty, shouldBlock],
  );
  const blocker = useBlocker(blockerFn);

  const openConfirmModal = useCallback(
    (onProceed: () => void, onCancel: () => void) => {
      // Track liveness so StrictMode cleanup or destroy() cannot trigger callbacks.
      let active = true;
      const instance = modal.confirm({
        title: t('unsavedChanges.title'),
        content: t('unsavedChanges.discardMessage'),
        okText: t('unsavedChanges.leave'),
        okButtonProps: { danger: true },
        cancelText: t('cancel'),
        onOk: () => {
          if (!active) return;
          active = false;
          onProceed();
        },
        onCancel: () => {
          if (!active) return;
          active = false;
          onCancel();
        },
      });
      return {
        destroy: () => {
          active = false;
          instance.destroy();
        },
      };
    },
    [modal, t],
  );

  useEffect(() => {
    if (!dirty) return;
    const onBeforeUnload = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      // Chrome below 119 ignores preventDefault here, and the build still targets chrome89.
      // oxlint-disable-next-line typescript/no-deprecated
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

    const handle = openConfirmModal(
      () => blocker.proceed(),
      () => blocker.reset(),
    );
    return () => handle.destroy();
  }, [blocker, dirty, openConfirmModal]);

  useEffect(() => {
    if (!dirty) {
      activeConfirmRef.current?.destroy();
      activeConfirmRef.current = null;
    }
  }, [dirty]);

  useEffect(
    () => () => {
      activeConfirmRef.current?.destroy();
      activeConfirmRef.current = null;
    },
    [],
  );

  const confirmLeave = useCallback<ConfirmLeaveAction>(
    (action) => {
      if (!dirty) {
        void action();
        return;
      }

      activeConfirmRef.current?.destroy();
      let handle: { destroy: () => void } | null = null;
      handle = openConfirmModal(
        () => {
          if (activeConfirmRef.current === handle) activeConfirmRef.current = null;
          void action();
        },
        () => {
          if (activeConfirmRef.current === handle) activeConfirmRef.current = null;
        },
      );
      activeConfirmRef.current = handle;
    },
    [dirty, openConfirmModal],
  );

  return {
    modalHolder: createElement(Fragment, { key: 'unsaved-changes-guard' }, modalContextHolder),
    confirmLeave,
  };
}

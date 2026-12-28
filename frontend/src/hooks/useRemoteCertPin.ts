import { useEffect, useLayoutEffect, useRef } from 'react';
import { useTranslation } from 'react-i18next';
import type { MessageInstance } from 'antd/es/message/interface';
import type { HookAPI as ModalHookAPI } from 'antd/es/modal/useModal';

import { HttpUtil } from '@/utils';

export interface RemoteCertTarget {
  server: string;
  sni?: string;
}

export type RemoteCertTargetSource = RemoteCertTarget | (() => Promise<RemoteCertTarget | null>);

interface UseRemoteCertPinArgs {
  messageApi: MessageInstance;
  modal: ModalHookAPI;
  setLoading: (loading: boolean) => void;
  scopeKey: string;
  getScopeKey?: () => string;
  active?: boolean;
}

export function mergeCertPins(current: string[], hashes: string[]): string[] {
  return Array.from(new Set([...current, ...hashes]));
}

// Reads the live leaf-certificate hash a TLS endpoint serves, fenced to the active editor target.
export function useRemoteCertPin({
  messageApi,
  modal,
  setLoading,
  scopeKey,
  getScopeKey,
  active = true,
}: UseRemoteCertPinArgs) {
  const { t } = useTranslation();
  const mountedRef = useRef(true);
  const activeRef = useRef(active);
  const scopeKeyRef = useRef(scopeKey);
  const getScopeKeyRef = useRef(getScopeKey);
  const generationRef = useRef(0);
  const loadingGenRef = useRef<number | null>(null);

  useLayoutEffect(() => {
    getScopeKeyRef.current = getScopeKey;
  }, [getScopeKey]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current += 1;
      loadingGenRef.current = null;
    };
  }, []);

  useLayoutEffect(() => {
    const changed = scopeKeyRef.current !== scopeKey || activeRef.current !== active;
    scopeKeyRef.current = scopeKey;
    activeRef.current = active;
    if (changed) {
      generationRef.current += 1;
      if (loadingGenRef.current !== null) {
        loadingGenRef.current = null;
        setLoading(false);
      }
    }
  }, [scopeKey, active, setLoading]);

  const readCurrentScope = () =>
    getScopeKeyRef.current ? getScopeKeyRef.current() : scopeKeyRef.current;

  const isValid = (gen: number, capturedScope: string) =>
    mountedRef.current &&
    activeRef.current &&
    generationRef.current === gen &&
    readCurrentScope() === capturedScope;

  const finishLoading = (gen: number) => {
    if (mountedRef.current && loadingGenRef.current === gen) {
      loadingGenRef.current = null;
      setLoading(false);
    }
  };

  const requestCertHash = async (
    gen: number,
    capturedScope: string,
    frozenTarget: RemoteCertTarget,
    apply: (hashes: string[]) => void,
    allowPrivate: boolean,
  ): Promise<void> => {
    try {
      const msg = await HttpUtil.post(
        '/panel/api/server/getRemoteCertHash',
        {
          server: frozenTarget.server,
          ...(frozenTarget.sni ? { sni: frozenTarget.sni } : {}),
          allowPrivate,
        },
        { silent: true },
      );
      if (!isValid(gen, capturedScope)) return;
      // The SSRF guard refuses a LAN/loopback endpoint until the operator confirms it.
      const blocked = (msg?.obj as { privateTarget?: boolean } | null | undefined)?.privateTarget;
      if (!msg?.success && blocked && !allowPrivate) {
        finishLoading(gen);
        modal.confirm({
          title: t('pages.inbounds.form.scanPrivateConfirmTitle'),
          content: t('pages.inbounds.form.scanPrivateConfirmContent', {
            target: frozenTarget.server,
          }),
          okText: t('confirm'),
          cancelText: t('cancel'),
          onOk: () => {
            if (!isValid(gen, capturedScope)) return;
            const retryGen = ++generationRef.current;
            loadingGenRef.current = retryGen;
            setLoading(true);
            return requestCertHash(retryGen, capturedScope, frozenTarget, apply, true);
          },
        });
        return;
      }
      if (!msg?.success) {
        messageApi.warning(msg?.msg || t('pages.inbounds.form.pinFromRemoteFailed'));
        return;
      }
      const hashes = (msg.obj as string[] | undefined) ?? [];
      if (hashes.length > 0 && isValid(gen, capturedScope)) apply(hashes);
    } catch {
      if (isValid(gen, capturedScope)) {
        messageApi.warning(t('pages.inbounds.form.pinFromRemoteFailed'));
      }
    } finally {
      finishLoading(gen);
    }
  };

  const fetchRemoteCertPins = async (
    targetSource: RemoteCertTargetSource,
    apply: (hashes: string[]) => void,
  ): Promise<void> => {
    if (!mountedRef.current || !activeRef.current) return;
    const capturedScope = readCurrentScope();
    // Sync scopeKeyRef so a just-committed synchronous form edit does not self-invalidate on render.
    scopeKeyRef.current = capturedScope;
    const gen = ++generationRef.current;
    loadingGenRef.current = gen;
    setLoading(true);
    let resolved: RemoteCertTarget | null;
    try {
      resolved = typeof targetSource === 'function' ? await targetSource() : targetSource;
    } catch {
      if (isValid(gen, capturedScope)) {
        messageApi.warning(t('pages.inbounds.form.pinFromRemoteFailed'));
      }
      finishLoading(gen);
      return;
    }
    if (!isValid(gen, capturedScope) || !resolved) {
      finishLoading(gen);
      return;
    }
    const frozenTarget: RemoteCertTarget = {
      server: resolved.server,
      ...(resolved.sni ? { sni: resolved.sni } : {}),
    };
    await requestCertHash(gen, capturedScope, frozenTarget, apply, false);
  };

  return fetchRemoteCertPins;
}

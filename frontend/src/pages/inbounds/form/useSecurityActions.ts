import { useEffect, useRef, type Dispatch, type SetStateAction } from 'react';
import { useTranslation } from 'react-i18next';
import { useWatch, type UseFormReturn } from 'react-hook-form';
import type { MessageInstance } from 'antd/es/message/interface';
import type { HookAPI as ModalHookAPI } from 'antd/es/modal/useModal';

import { HttpUtil, RandomUtil, type Msg } from '@/utils';
import { mergeCertPins, useRemoteCertPin } from '@/hooks/useRemoteCertPin';
import { createTlsSettingsWithDefaultCert } from '@/lib/xray/inbound-tls-defaults';
import { RealityStreamSettingsSchema } from '@/schemas/protocols/security/reality';
import { tlsCertUsesFiles } from '@/schemas/protocols/security/tls';
import type { InboundFormValues } from '@/schemas/forms/inbound-form';
import type { RealityScanResult } from '@/generated/types';

// Runs a request the dialog waits for. Resolves to null once the dialog shows another inbound.
export type DialogRequest = <T>(send: () => Promise<Msg<T>>) => Promise<Msg<T> | null>;

interface UseSecurityActionsArgs {
  methods: UseFormReturn<InboundFormValues>;
  setSaving: Dispatch<SetStateAction<boolean>>;
  request: DialogRequest;
  messageApi: MessageInstance;
  modal: ModalHookAPI;
  /*
   * Node the inbound is deployed to (null = central panel). "Set Cert from
   * Panel" must read the node's own cert paths for a node-assigned inbound —
   * the central panel's paths don't exist on the node. See issue #4854.
   */
  nodeId: number | null;
  setScanResult: Dispatch<SetStateAction<RealityScanResult | null>>;
  setScanning: Dispatch<SetStateAction<boolean>>;
  open?: boolean;
  sessionKey?: number;
}

/*
 * Server-side TLS / Reality key + certificate generation handlers for the
 * inbound modal's security tab. Each talks to a /panel server endpoint and
 * writes the result back into the form. Lifted out of InboundFormModal so
 * the modal body stays focused on orchestration.
 */
export function useSecurityActions({
  methods,
  setSaving,
  request,
  messageApi,
  modal,
  nodeId,
  setScanResult,
  setScanning,
  open = true,
  sessionKey = 0,
}: UseSecurityActionsArgs) {
  const { t } = useTranslation();
  const setValue = methods.setValue as unknown as (name: string, value: unknown) => void;
  const getValues = methods.getValues as unknown as (name?: string) => unknown;
  const sessionRef = useRef(sessionKey);
  useEffect(() => {
    sessionRef.current = sessionKey;
  }, [sessionKey]);

  const genRealityKeypair = async () => {
    const msg = await request(() => HttpUtil.get('/panel/api/server/getNewX25519Cert'));
    if (!msg?.success) return;
    const obj = msg.obj as { privateKey: string; publicKey: string };
    setValue('streamSettings.realitySettings.privateKey', obj.privateKey);
    setValue('streamSettings.realitySettings.settings.publicKey', obj.publicKey);
  };

  const clearRealityKeypair = () => {
    setValue('streamSettings.realitySettings.privateKey', '');
    setValue('streamSettings.realitySettings.settings.publicKey', '');
  };

  const genMldsa65 = async () => {
    const msg = await request(() => HttpUtil.get('/panel/api/server/getNewmldsa65'));
    if (!msg?.success) return;
    const obj = msg.obj as { seed: string; verify: string };
    setValue('streamSettings.realitySettings.mldsa65Seed', obj.seed);
    setValue('streamSettings.realitySettings.settings.mldsa65Verify', obj.verify);
  };

  const clearMldsa65 = () => {
    setValue('streamSettings.realitySettings.mldsa65Seed', '');
    setValue('streamSettings.realitySettings.settings.mldsa65Verify', '');
  };

  /*
   * replaceServerNames is for picking a target wholesale: keeping the previous
   * target's SNI would leave a REALITY config that cannot work.
   */
  const applyRealityScanResult = (r: RealityScanResult, replaceServerNames = false) => {
    setScanResult(r);
    setValue('streamSettings.realitySettings.target', r.target);
    /*
     * Names off an untrusted chain are not usable as SNI; names off a trusted
     * one are, even when the SNI sent did not match them, which is how a stale
     * SNI recovers instead of failing every rescan.
     */
    if (replaceServerNames) {
      setValue('streamSettings.realitySettings.serverNames', r.serverNames ?? []);
    } else if ((r.certValid || r.certChainValid) && r.serverNames?.length) {
      setValue('streamSettings.realitySettings.serverNames', r.serverNames);
    }
  };

  const scannedFields = () =>
    JSON.stringify(
      ['target', 'serverNames', 'xver'].map((key) =>
        getValues(`streamSettings.realitySettings.${key}`),
      ),
    );

  const scanRealityTarget = async (allowPrivate = false) => {
    const target = (
      (getValues('streamSettings.realitySettings.target') as string | undefined) ?? ''
    ).trim();
    if (!target) {
      messageApi.warning(t('pages.inbounds.form.realityTargetRequired'));
      return;
    }
    const xver = Number(getValues('streamSettings.realitySettings.xver')) || 0;
    /*
     * Clients dial the target but send an SNI from serverNames, so the probe
     * must too — a fronting proxy answers a bare target name with its default
     * certificate, which then reads as an untrusted target.
     */
    const serverNames =
      (getValues('streamSettings.realitySettings.serverNames') as string[] | undefined) ?? [];
    const sni = (serverNames.find((n) => typeof n === 'string' && n.trim() !== '') ?? '').trim();
    const scanned = scannedFields();
    setScanning(true);
    try {
      const msg = await HttpUtil.post<RealityScanResult>(
        '/panel/api/server/scanRealityTarget',
        { target, sni, xver, allowPrivate },
        { silent: true },
      );
      // During the scan the dialog may have opened another inbound, or the operator typed on.
      if (sessionRef.current !== sessionKey || scannedFields() !== scanned) return;
      if (!msg?.success || !msg.obj) {
        setScanResult(null);
        messageApi.error(msg?.msg || t('pages.inbounds.toasts.scanRealityTargetError'));
        return;
      }
      const r = msg.obj;
      applyRealityScanResult(r);
      /*
       * The SSRF guard refuses a LAN/Docker target until the operator confirms
       * it; the retry carries the opt-in for this one probe.
       */
      if (r.privateTarget && !allowPrivate) {
        modal.confirm({
          title: t('pages.inbounds.form.scanPrivateConfirmTitle'),
          content: t('pages.inbounds.form.scanPrivateConfirmContent', {
            target: r.target || target,
          }),
          okText: t('confirm'),
          cancelText: t('cancel'),
          onOk: () => scanRealityTarget(true),
        });
        return;
      }
      if (!r.feasible) {
        messageApi.warning(r.reason || t('pages.inbounds.toasts.scanRealityTargetNotFeasible'));
      } else if (r.privateTarget) {
        messageApi.warning(t('pages.inbounds.toasts.scanRealityTargetPrivate'));
      } else {
        messageApi.success(t('pages.inbounds.toasts.scanRealityTargetFeasible'));
      }
    } finally {
      if (sessionRef.current === sessionKey) setScanning(false);
    }
  };

  const scanRealityCandidates = async (targets?: string): Promise<RealityScanResult[]> => {
    const msg = await HttpUtil.post<RealityScanResult[]>(
      '/panel/api/server/scanRealityTargets',
      targets ? { targets } : {},
      { silent: true },
    );
    if (!msg?.success || !Array.isArray(msg.obj)) {
      messageApi.error(msg?.msg || t('pages.inbounds.toasts.scanRealityTargetError'));
      return [];
    }
    return msg.obj;
  };

  const randomizeShortIds = () => {
    setValue('streamSettings.realitySettings.shortIds', RandomUtil.randomShortIds());
  };

  const randomizeSpiderX = () => {
    setValue('streamSettings.realitySettings.settings.spiderX', `/${RandomUtil.randomSeq(15)}`);
  };

  const getNewEchCert = async () => {
    const sni = getValues('streamSettings.tlsSettings.serverName');
    const msg = await request(() => HttpUtil.post('/panel/api/server/getNewEchCert', { sni }));
    if (!msg?.success) return;
    const obj = msg.obj as { echServerKeys: string; echConfigList: string };
    setValue('streamSettings.tlsSettings.echServerKeys', obj.echServerKeys);
    setValue('streamSettings.tlsSettings.settings.echConfigList', obj.echConfigList);
  };

  const clearEchCert = () => {
    setValue('streamSettings.tlsSettings.echServerKeys', '');
    setValue('streamSettings.tlsSettings.settings.echConfigList', '');
  };

  const watchedProtocol = useWatch({ control: methods.control, name: 'protocol' }) as
    | string
    | undefined;
  const watchedPort = useWatch({ control: methods.control, name: 'port' }) as
    | number
    | string
    | undefined;
  const watchedNetwork = useWatch({
    control: methods.control,
    name: 'streamSettings.network' as never,
  }) as string | undefined;
  const watchedSecurity = useWatch({
    control: methods.control,
    name: 'streamSettings.security' as never,
  }) as string | undefined;
  const watchedServerName = useWatch({
    control: methods.control,
    name: 'streamSettings.tlsSettings.serverName' as never,
  }) as string | undefined;
  const certPinScopeKey = JSON.stringify([
    sessionKey,
    watchedProtocol ?? '',
    Number(watchedPort) || 0,
    watchedNetwork ?? '',
    watchedSecurity ?? '',
    String(watchedServerName ?? '').trim(),
  ]);
  const fetchRemoteCertPins = useRemoteCertPin({
    messageApi,
    modal,
    setLoading: setSaving,
    scopeKey: certPinScopeKey,
    getScopeKey: () =>
      JSON.stringify([
        sessionKey,
        String(getValues('protocol') ?? ''),
        Number(getValues('port')) || 0,
        String(getValues('streamSettings.network') ?? ''),
        String(getValues('streamSettings.security') ?? ''),
        String(getValues('streamSettings.tlsSettings.serverName') ?? '').trim(),
      ]),
    active: open,
  });

  const mergeIntoPinnedPeerCerts = (hashes: string[]) => {
    const current =
      (getValues('streamSettings.tlsSettings.settings.pinnedPeerCertSha256') as
        | string[]
        | undefined) ?? [];
    setValue(
      'streamSettings.tlsSettings.settings.pinnedPeerCertSha256',
      mergeCertPins(current, hashes),
    );
  };

  // Pins the first certificate the saved inbound will present, read from the mode its row
  // is in: the other mode keeps the values it had before the switch.
  const pinFromCert = async () => {
    const certs = (getValues('streamSettings.tlsSettings.certificates') ?? []) as Array<{
      useFile?: boolean;
      usage?: string;
      certificateFile?: string;
      certificate?: string[];
    }>;
    const own = certs.find((cert) => cert.usage !== 'verify') ?? {};
    const usesFiles = tlsCertUsesFiles(own);
    const certFile = usesFiles ? (own.certificateFile ?? '').trim() : '';
    const certContent = usesFiles ? '' : (own.certificate ?? []).join('\n').trim();
    if (!certFile && !certContent) {
      messageApi.warning(t('pages.inbounds.setDefaultCertEmpty'));
      return;
    }
    // A path names a file on the host the inbound runs on; inline content is hashed right here.
    const msg = await request(() =>
      certFile && typeof nodeId === 'number'
        ? HttpUtil.post(`/panel/api/nodes/certHash/${nodeId}`, { certFile })
        : HttpUtil.post('/panel/api/server/getCertHash', { certFile, certContent }),
    );
    if (!msg) return;
    if (!msg.success) {
      messageApi.warning(msg.msg || t('pages.inbounds.setDefaultCertEmpty'));
      return;
    }
    const hashes = (msg.obj as string[] | undefined) ?? [];
    if (hashes.length > 0) mergeIntoPinnedPeerCerts(hashes);
  };

  /*
   * Fill the pinned-cert field by pinging the configured SNI: fetches the live
   * remote certificate hash via `xray tls ping`. Useful when the panel doesn't
   * hold the cert file (a CDN front / external endpoint).
   */
  const pinFromRemote = async () => {
    const server = (
      (getValues('streamSettings.tlsSettings.serverName') as string | undefined) ?? ''
    ).trim();
    if (!server) {
      messageApi.warning(t('pages.inbounds.form.pinFromRemoteNoSni'));
      return;
    }
    /*
     * `xray tls ping` defaults to :443, but a self-hosted inbound rarely
     * listens there. Append the inbound's own port (unless the SNI already
     * carries one) so the ping reaches the actual TLS endpoint.
     */
    const port = getValues('port') as number | undefined;
    const target = /:\d+$/.test(server) || !port ? server : `${server}:${port}`;
    await fetchRemoteCertPins({ server: target }, mergeIntoPinnedPeerCerts);
  };

  const setCertFromPanel = async (certName: number) => {
    // An inbound on a node reads the node's own files, whose paths this panel's settings do not hold.
    const msg = await request(() =>
      typeof nodeId === 'number'
        ? HttpUtil.get(`/panel/api/nodes/webCert/${nodeId}`, undefined, { silent: true })
        : HttpUtil.post('/panel/api/setting/all', undefined, { silent: true }),
    );
    if (!msg) return;
    const obj = msg.obj as { webCertFile?: string; webKeyFile?: string } | null;
    if (!msg.success || (!obj?.webCertFile && !obj?.webKeyFile)) {
      messageApi.warning((!msg.success && msg.msg) || t('pages.inbounds.setDefaultCertEmpty'));
      return;
    }
    setValue(
      `streamSettings.tlsSettings.certificates.${certName}.certificateFile`,
      obj.webCertFile ?? '',
    );
    setValue(`streamSettings.tlsSettings.certificates.${certName}.keyFile`, obj.webKeyFile ?? '');
  };

  const clearCertFiles = (certName: number) => {
    setValue(`streamSettings.tlsSettings.certificates.${certName}.certificateFile`, '');
    setValue(`streamSettings.tlsSettings.certificates.${certName}.keyFile`, '');
  };

  const onSecurityChange = async (next: string) => {
    setScanResult(null);
    const current = (getValues('streamSettings') as Record<string, unknown>) ?? {};
    const cleaned: Record<string, unknown> = { ...current, security: next };
    delete cleaned.tlsSettings;
    delete cleaned.realitySettings;
    if (next === 'tls') {
      const network = (current.network as string | undefined) ?? '';
      cleaned.tlsSettings = createTlsSettingsWithDefaultCert(
        network,
        getValues('protocol') as string,
      );
    }
    if (next === 'reality') {
      const reality = RealityStreamSettingsSchema.parse({}) as Record<string, unknown>;
      reality.target = '';
      reality.serverNames = [];
      reality.shortIds = RandomUtil.randomShortIds();
      cleaned.realitySettings = reality;
    }
    setValue('streamSettings', cleaned);
    if (next === 'reality') {
      randomizeSpiderX();
      try {
        const msg = await HttpUtil.get('/panel/api/server/getNewX25519Cert');
        if (sessionRef.current === sessionKey && msg?.success) {
          const obj = msg.obj as { privateKey: string; publicKey: string };
          setValue('streamSettings.realitySettings.privateKey', obj.privateKey);
          setValue('streamSettings.realitySettings.settings.publicKey', obj.publicKey);
        }
      } catch {
        /* best-effort: leave keypair fields empty if server call fails */
      }
    }
  };

  return {
    genRealityKeypair,
    clearRealityKeypair,
    genMldsa65,
    clearMldsa65,
    scanRealityTarget,
    scanRealityCandidates,
    applyRealityScanResult,
    randomizeShortIds,
    randomizeSpiderX,
    getNewEchCert,
    clearEchCert,
    pinFromCert,
    pinFromRemote,
    setCertFromPanel,
    clearCertFiles,
    onSecurityChange,
  };
}

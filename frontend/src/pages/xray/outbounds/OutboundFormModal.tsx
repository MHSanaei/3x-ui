import { useCallback, useEffect, useId, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Form, Input, InputNumber, Modal, Radio, Select, Space, Tabs, message } from 'antd';
import { Controller, FormProvider, useForm, useWatch } from 'react-hook-form';
import { parseOutboundLink } from '@/api/outboundLink';
import { FinalMaskField, SniffingField } from '@/lib/xray/forms/fields';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { JsonEditor } from '@/components/form';
import { deriveWireguardPublicKey } from '@/utils';
import { AmneziaWGOutboundSettingsSchema } from '@/schemas/protocols/outbound';
import {
  formValuesToWirePayload,
  isSupportedOutboundProtocol,
  isVisionFlow,
  rawOutboundToFormValues,
} from '@/lib/xray/outbound-form-adapter';
import { parseJsonObject } from '@/lib/xray/json-error';
import XDriveForm from '@/lib/xray/forms/transport/XDriveForm';
import { XHttpChunkSizeSchema, XMUX_FRESH_DEFAULTS } from '@/schemas/protocols/stream/xhttp';
import { OutboundFormBaseSchema, type OutboundFormValues } from '@/schemas/forms/outbound-form';
import {
  MAX_OPENVPN_PROFILE_BYTES,
  normalizeOpenVPNServerName,
} from '@/schemas/protocols/outbound/openvpn';
import {
  canEnableOutboundReality,
  canEnableOutboundStream,
  canEnableOutboundTls,
  canEnableTlsFlow,
} from '@/lib/xray/protocol-capabilities';

import {
  FLOW_OPTIONS,
  HYSTERIA_NETWORK_OPTION,
  MASQUE_NETWORK_OPTION,
  networkOptionsFor,
  PROTOCOL_OPTIONS,
  SERVER_PROTOCOLS,
  TARGET_STRATEGY_OPTIONS,
} from './outbound-form-constants';
import {
  applyNetworkChange,
  buildAddModeValues,
  hysteriaStreamSlice,
  masqueStreamSlice,
  newProtocolValues,
  newStreamSlice,
  newTlsAlpn,
  streamForProtocol,
} from './outbound-form-helpers';
import {
  BlackholeFields,
  DnsFields,
  FreedomFields,
  HttpFields,
  LoopbackFields,
  MasqueFields,
  ServerTarget,
  ShadowsocksFields,
  SocksFields,
  TrojanFields,
  VlessFields,
  VmessFields,
  WireguardFields,
} from './protocols';
import { AmneziawgFields } from './protocols';
import OpenVPNFields from './OpenVPNFields';
import {
  GrpcForm,
  HttpUpgradeForm,
  HysteriaForm,
  KcpForm,
  MasqueForm,
  MultiplexForm,
  RawForm,
  SockoptForm,
  WsForm,
  XhttpForm,
} from './transport';
import { RealityForm, TlsForm } from './security';
import './OutboundFormModal.css';

type StreamValue = OutboundFormValues['streamSettings'];

interface OutboundFormModalProps {
  openvpnEnabled?: boolean;
  initialProtocol?: 'openvpn';
  open: boolean;
  outbound: Record<string, unknown> | null;
  existingTags: string[];
  dialerProxyTags?: string[];
  disabledTags?: ReadonlySet<string>;
  onClose: () => void;
  onConfirm: (outbound: Record<string, unknown>) => void;
}

export default function OutboundFormModal({
  open,
  outbound: outboundProp,
  existingTags,
  dialerProxyTags,
  disabledTags,
  onClose,
  onConfirm,
  openvpnEnabled,
  initialProtocol,
}: OutboundFormModalProps) {
  const { t } = useTranslation();
  const uid = useId();
  const [messageApi, messageContextHolder] = message.useMessage();
  const [modal, modalContextHolder] = Modal.useModal();
  const action = useRef(0);
  // One import at a time, owned by the editing session that started it; the form is locked meanwhile.
  const linkImport = useRef<AbortController | null>(null);
  const [importing, setImporting] = useState(false);
  const invalidatePending = useCallback(() => {
    action.current++;
    linkImport.current?.abort();
    linkImport.current = null;
    setImporting(false);
  }, []);
  const methods = useForm<OutboundFormValues>({ defaultValues: buildAddModeValues() });
  const [activeKey, setActiveKey] = useState('1');
  const [formSession, setFormSession] = useState(0);
  const [jsonText, setJsonText] = useState('');
  const [jsonDirty, setJsonDirty] = useState(false);
  const [linkInput, setLinkInput] = useState('');

  const isEdit = outboundProp != null;
  const editingOpenVPN = String(outboundProp?.protocol ?? '').toLowerCase() === 'openvpn';
  const title = isEdit
    ? `${t('edit')} ${t('pages.xray.Outbounds')}`
    : `+ ${t('pages.xray.Outbounds')}`;
  const okText = isEdit ? t('pages.clients.submitEdit') : t('create');

  const tag = (useWatch({ control: methods.control, name: 'tag' }) ?? '') as string;
  const protocol = (useWatch({ control: methods.control, name: 'protocol' }) ?? 'vless') as string;
  const network = (useWatch({ control: methods.control, name: 'streamSettings.network' }) ??
    '') as string;
  const security = (useWatch({ control: methods.control, name: 'streamSettings.security' }) ??
    'none') as string;
  const storedFlow = (useWatch({ control: methods.control, name: 'settings.flow' }) ??
    '') as string;
  const encryption = useWatch({ control: methods.control, name: 'settings.encryption' }) as
    | string
    | undefined;
  const reverseTag = useWatch({ control: methods.control, name: 'settings.reverseTag' });
  const wgSecretKey = useWatch({ control: methods.control, name: 'settings.secretKey' }) as
    | string
    | undefined;

  const streamAllowed = canEnableOutboundStream({ protocol });
  const tlsAllowed = canEnableOutboundTls({ protocol, streamSettings: { network, security } });
  const realityAllowed = canEnableOutboundReality({
    protocol,
    streamSettings: { network, security },
  });
  const tlsFlowAllowed = canEnableTlsFlow({
    protocol,
    settings: { encryption },
    streamSettings: { network, security },
  });
  const flow = tlsFlowAllowed ? storedFlow : '';

  // Populate the form from a share link or proxy URL for review before saving.
  async function importLink() {
    const link = linkInput.trim();
    if (!link || linkImport.current) return;
    // The import replaces the form, so a submit still validating the old values is dropped.
    action.current++;
    const request = new AbortController();
    linkImport.current = request;
    setImporting(true);
    const result = await parseOutboundLink(link, { signal: request.signal, includeProxy: true });
    if (request.signal.aborted) return;
    linkImport.current = null;
    setImporting(false);
    if (result.ok) applyImportedOutbound(result.outbound);
    else messageApi.error(result.error);
  }

  // The current tag is preserved when the parsed link doesn't carry one.
  function applyImportedOutbound(parsed: Record<string, unknown>) {
    if (!isSupportedOutboundProtocol(parsed.protocol)) {
      messageApi.error(t('pages.xray.outboundForm.linkInvalid'));
      return;
    }
    const currentTag = methods.getValues('tag');
    if (!parsed.tag && currentTag) parsed.tag = currentTag;
    const next = rawOutboundToFormValues(parsed);
    methods.reset(next);
    setFormSession((n) => n + 1);
    setJsonText(formatOutboundJsonEditor(next));
    setJsonDirty(false);
    setLinkInput('');
    messageApi.success(t('pages.xray.outboundForm.linkImported'));
    switchTab('1');
  }

  useEffect(() => {
    if (!open) return;
    const initial = outboundProp
      ? rawOutboundToFormValues(outboundProp)
      : initialProtocol
        ? rawOutboundToFormValues({ protocol: initialProtocol })
        : buildAddModeValues();
    methods.reset(initial);
    setFormSession((n) => n + 1);
    setActiveKey('1');
    setJsonText(formatOutboundJsonEditor(initial));
    setJsonDirty(false);
    setLinkInput('');
    // Closing or switching the edited outbound drops an import still in flight.
    return invalidatePending;
  }, [open, outboundProp, initialProtocol, methods, invalidatePending]);

  useEffect(() => {
    if (!streamAllowed) return;
    // The watched network lags one render behind a reset, so read the stream the form holds now.
    const stream = (methods.getValues('streamSettings') ?? {}) as Record<string, unknown>;
    // Wireguard dials its own UDP: only finalmask and sockopt apply. A stored transport is cleared,
    // so the transmission and security blocks stay hidden.
    if (protocol === 'wireguard') {
      if (!stream.network) return;
      const { sockopt, finalmask } = stream;
      methods.setValue('streamSettings', {
        ...(sockopt !== undefined && { sockopt }),
        ...(finalmask !== undefined && { finalmask }),
      } as StreamValue);
      return;
    }
    if (stream.network) return;
    // A stream that names no transport still carries sockopt, masks or TLS over the default RAW.
    methods.setValue('streamSettings', {
      security: 'none',
      ...stream,
      ...newStreamSlice('tcp'),
      ...(stream.tcpSettings !== undefined && { tcpSettings: stream.tcpSettings }),
    } as StreamValue);
  }, [streamAllowed, network, protocol, methods]);

  useEffect(() => {
    if (protocol !== 'masque') return;
    if (network === 'masque' && security === 'tls') return;
    const existing = (methods.getValues('streamSettings') ?? {}) as Record<string, unknown>;
    const slice = masqueStreamSlice();
    if (existing.masqueSettings) slice.masqueSettings = existing.masqueSettings;
    if (existing.tlsSettings) slice.tlsSettings = existing.tlsSettings;
    methods.setValue('streamSettings', slice as StreamValue);
  }, [protocol, network, security, methods]);

  useEffect(() => {
    if (protocol !== 'hysteria') return;
    if (network === 'hysteria' && security === 'tls') return;
    const existing = (methods.getValues('streamSettings') ?? {}) as Record<string, unknown>;
    const slice = hysteriaStreamSlice();
    if (existing.hysteriaSettings) slice.hysteriaSettings = existing.hysteriaSettings;
    if (existing.tlsSettings) slice.tlsSettings = existing.tlsSettings;
    methods.setValue('streamSettings', slice as StreamValue);
  }, [protocol, network, security, methods]);

  useEffect(() => {
    if (protocol !== 'wireguard') return;
    methods.setValue('settings.pubKey', deriveWireguardPublicKey(wgSecretKey?.trim()));
  }, [protocol, wgSecretKey, methods]);

  useEffect(() => {
    /* eslint-disable-next-line react-hooks/incompatible-library */
    const sub = methods.watch((_value, { name, type }) => {
      if (name !== 'protocol' || type !== 'change') return;
      const nextProtocol = methods.getValues('protocol');
      const next = newProtocolValues(nextProtocol);
      methods.setValue('settings', next.settings);
      methods.setValue('passthroughSettings', undefined);
      const stream = methods.getValues('streamSettings') as Record<string, unknown> | undefined;
      methods.setValue('streamSettings', streamForProtocol(nextProtocol, stream) as StreamValue);
    });
    return () => sub.unsubscribe();
  }, [methods]);

  function onSecurityChange(next: string) {
    const stream = (methods.getValues('streamSettings') ?? {}) as Record<string, unknown>;
    const cleaned = { ...stream };
    delete cleaned.tlsSettings;
    delete cleaned.realitySettings;
    if (next === 'tls') {
      cleaned.tlsSettings = {
        serverName: '',
        alpn: newTlsAlpn(protocol, network),
        fingerprint: '',
        echConfigList: '',
        verifyPeerCertByName: '',
        pinnedPeerCertSha256: '',
      };
    } else if (next === 'reality') {
      cleaned.realitySettings = {
        publicKey: '',
        fingerprint: 'chrome',
        serverName: '',
        shortId: '',
        spiderX: '',
        mldsa65Verify: '',
      };
    }
    cleaned.security = next;
    methods.setValue('streamSettings', cleaned as StreamValue);
  }

  /*
   * Network change cascade: swap the per-network sub-key (tcpSettings,
   * wsSettings, etc.) so the DU branch matches. Preserve security if
   * the new network supports it, otherwise force back to 'none'.
   */
  // XDRIVE multiplexes even when nothing asks for it and refuses "skip" (validateXDrive).
  function onNetworkChange(next: string) {
    const stream = (methods.getValues('streamSettings') ?? {}) as Record<string, unknown>;
    methods.setValue('streamSettings', applyNetworkChange(protocol, stream, next) as StreamValue);
    if (next === 'xdrive' && methods.getValues('multiplex.xudpProxyUDP443') === 'skip') {
      methods.setValue('multiplex.xudpProxyUDP443', 'reject');
    }
  }

  function onXmuxToggle(checked: boolean) {
    if (!checked) return;
    const existing = methods.getValues('streamSettings.xhttpSettings.xmux');
    const hasValues = existing && typeof existing === 'object' && Object.keys(existing).length > 0;
    if (hasValues) return;
    methods.setValue('streamSettings.xhttpSettings.xmux', { ...XMUX_FRESH_DEFAULTS });
  }

  const duplicateTag = useMemo(() => {
    const myTag = tag.trim();
    if (!myTag) return false;
    if (isEdit && (outboundProp?.tag as string | undefined) === myTag) return false;
    return (existingTags || []).includes(myTag);
  }, [tag, existingTags, isEdit, outboundProp]);

  /*
   * Bridge form <-> JSON tab: when leaving the JSON tab back to Basic, push
   * any edits into form state. When entering JSON tab, snapshot current
   * form values so the user sees the live shape.
   */
  function formatOutboundJsonEditor(values: OutboundFormValues): string {
    const payload = formValuesToWirePayload(values);
    const display = Object.hasOwn(payload, 'tag') ? payload : { tag: '', ...payload };
    return JSON.stringify(display, null, 2);
  }

  function parseJsonEditorValues(): OutboundFormValues | null {
    const result = parseJsonObject(jsonText, 'JSON');
    if (!result.ok) {
      messageApi.error(result.error);
      return null;
    }
    const obj: Record<string, unknown> = { ...result.value };
    if (Object.hasOwn(obj, 'protocol') && !isSupportedOutboundProtocol(obj.protocol)) {
      messageApi.error(
        t('pages.inbounds.toasts.invalidField', {
          field: t('protocol'),
          reason: t('pages.login.toasts.invalidFormData'),
        }),
      );
      return null;
    }
    // Keep the form's current tag when pasted JSON omits the "tag" key (mirrors importLink).
    const currentTag = methods.getValues('tag') ?? '';
    if (!Object.hasOwn(obj, 'tag') && currentTag.trim()) obj.tag = currentTag;
    return rawOutboundToFormValues(obj);
  }

  function commitJsonToForm(next: OutboundFormValues) {
    methods.reset(next);
    setFormSession((n) => n + 1);
    setJsonDirty(false);
  }

  function applyJsonToForm(): boolean {
    if (!jsonDirty || !jsonText.trim()) return true;
    const next = parseJsonEditorValues();
    if (!next) return false;
    commitJsonToForm(next);
    return true;
  }

  function switchTab(key: string) {
    if (typeof document !== 'undefined') {
      (document.activeElement as HTMLElement | null)?.blur?.();
    }
    setActiveKey(key);
  }

  function onTabChange(key: string) {
    invalidatePending();
    if (key === '2') {
      const values = methods.getValues();
      setJsonText(formatOutboundJsonEditor(values));
      setJsonDirty(false);
      switchTab(key);
      return;
    }
    if (key === '1' && activeKey === '2') {
      if (!applyJsonToForm()) return;
    }
    switchTab(key);
  }

  async function onOk() {
    if (linkImport.current) return;
    const pending = ++action.current;
    let values: OutboundFormValues;
    if (activeKey === '2') {
      if (!jsonText.trim()) return;
      const parsedValues = parseJsonEditorValues();
      if (!parsedValues) return;
      values = parsedValues;
    } else {
      if (!(await methods.trigger()) || pending !== action.current) return;
      values = methods.getValues();
    }
    if (values.protocol === 'amneziawg') {
      // InputNumber returns null when cleared. Both optional fields use zero for automatic selection.
      const result = AmneziaWGOutboundSettingsSchema.safeParse({
        ...values.settings,
        mtu: values.settings.mtu ?? 0,
        listenPort: values.settings.listenPort ?? 0,
      });
      if (!result.success) {
        const issue = result.error.issues[0];
        messageApi.error(
          t('pages.inbounds.toasts.invalidField', {
            field: issue.path.join('.'),
            reason: issue.message,
          }),
        );
        return;
      }
      values = { ...values, settings: result.data };
    }
    if (values.protocol === 'openvpn') {
      const profile = values.settings.profile;
      if (
        (!openvpnEnabled && !editingOpenVPN) ||
        !profile.trim() ||
        new TextEncoder().encode(profile).length > MAX_OPENVPN_PROFILE_BYTES
      ) {
        messageApi.error(t('pages.xray.openvpnInvalidProfile'));
        return;
      }
      const { username, password, serverName } = values.settings;
      if (!normalizeOpenVPNServerName(serverName).valid) {
        messageApi.error(t('pages.xray.openvpnImport.invalidServerName'));
        return;
      }
      if (
        Boolean(username) !== Boolean(password) ||
        new TextEncoder().encode(username).length > 255 ||
        new TextEncoder().encode(password).length > 255 ||
        ['\0', '\r', '\n'].some((character) => (username + password).includes(character))
      ) {
        messageApi.error(t('pages.xray.openvpnInvalidCredentials'));
        return;
      }
    }
    if (values.protocol !== 'openvpn' && values.streamSettings?.network === 'xhttp') {
      const result = XHttpChunkSizeSchema.safeParse(
        values.streamSettings.xhttpSettings?.uplinkChunkSize,
      );
      if (!result.success) {
        messageApi.error(result.error.issues[0].message);
        return;
      }
    }
    const tagValue = (values.tag ?? '').trim();
    if (!tagValue) {
      messageApi.error(t('pages.xray.outboundForm.tagRequired'));
      if (activeKey === '2') {
        commitJsonToForm(values);
        switchTab('1');
      }
      methods.setError('tag', {
        type: 'manual',
        message: 'pages.xray.outboundForm.tagRequired',
      });
      return;
    }
    if (tagValue.startsWith('_bl_')) {
      messageApi.error(t('pages.xray.balancer.reservedPrefix'));
      return;
    }
    const isDuplicateTag =
      (existingTags || []).includes(tagValue) &&
      !(isEdit && (outboundProp?.tag as string | undefined) === tagValue);
    if (isDuplicateTag) {
      messageApi.error('Tag already used by another outbound');
      return;
    }
    const submit = () => {
      if (pending !== action.current) return;
      action.current++;
      onConfirm(formValuesToWirePayload(values));
    };
    if (editingOpenVPN && values.protocol !== 'openvpn') {
      modal.confirm({
        title: t('pages.xray.openvpnImport.replace'),
        onOk: submit,
      });
      return;
    }
    submit();
  }

  return (
    <>
      {messageContextHolder}
      {modalContextHolder}
      <Modal
        open={open}
        title={title}
        okText={okText}
        cancelText={t('close')}
        mask={{ closable: false }}
        width={780}
        onOk={onOk}
        okButtonProps={{ disabled: importing }}
        onCancel={() => {
          invalidatePending();
          onClose();
        }}
        destroyOnHidden
      >
        <FormProvider {...methods}>
          <Form
            disabled={importing}
            colon={false}
            labelCol={{ md: { span: 8 } }}
            wrapperCol={{ md: { span: 14 } }}
            labelWrap
          >
            <Tabs
              className="outbound-form-tabs"
              activeKey={activeKey}
              onChange={onTabChange}
              items={[
                {
                  key: '1',
                  label: t('pages.xray.basicTemplate'),
                  children: (
                    <>
                      <FormField
                        label={t('protocol')}
                        name="protocol"
                        rules={{ validate: rhfZodValidate(OutboundFormBaseSchema.shape.tag) }}
                      >
                        <Select
                          id="protocol"
                          disabled={protocol === 'openvpn' && (editingOpenVPN || !!initialProtocol)}
                          options={PROTOCOL_OPTIONS.filter(
                            ({ value }) =>
                              value !== 'openvpn' || !!openvpnEnabled || protocol === 'openvpn',
                          )}
                        />
                      </FormField>

                      <Controller
                        control={methods.control}
                        name="tag"
                        rules={{ required: 'pages.xray.outboundForm.tagRequired' }}
                        render={({ field, fieldState }) => {
                          const errorMessage = fieldState.error?.message
                            ? t(fieldState.error.message, {
                                defaultValue: fieldState.error.message,
                              })
                            : '';
                          return (
                            <Form.Item
                              label={t('pages.xray.outbound.tag')}
                              htmlFor={`${uid}-tag`}
                              required
                              validateStatus={
                                errorMessage ? 'error' : duplicateTag ? 'warning' : undefined
                              }
                              help={
                                errorMessage ||
                                (duplicateTag
                                  ? t('pages.xray.outboundForm.tagDuplicate')
                                  : undefined)
                              }
                            >
                              <Input
                                id={`${uid}-tag`}
                                value={field.value}
                                onChange={(e) => field.onChange(e.target.value)}
                                onBlur={field.onBlur}
                                ref={field.ref}
                                placeholder={t('pages.xray.outboundForm.tagPlaceholder')}
                              />
                            </Form.Item>
                          );
                        }}
                      />

                      {protocol !== 'openvpn' && (
                        <FormField label={t('pages.xray.outbound.sendThrough')} name="sendThrough">
                          <Input placeholder={t('pages.xray.outboundForm.localIpPlaceholder')} />
                        </FormField>
                      )}

                      {/* Freedom's own card owns the strategy — the core migrates this
                          root key into the same sockopt value, so two knobs would race. */}
                      {protocol !== 'freedom' && protocol !== 'openvpn' && (
                        <FormField
                          label={t('pages.xray.outbound.targetStrategy')}
                          name="targetStrategy"
                          tooltip={t('pages.xray.outboundForm.targetStrategyHint')}
                        >
                          <Select allowClear placeholder="AsIs" options={TARGET_STRATEGY_OPTIONS} />
                        </FormField>
                      )}

                      {SERVER_PROTOCOLS.has(protocol) && <ServerTarget />}
                      {protocol === 'vmess' && <VmessFields />}
                      {protocol === 'vless' && <VlessFields />}
                      {protocol === 'trojan' && <TrojanFields />}
                      {protocol === 'shadowsocks' && <ShadowsocksFields />}
                      {protocol === 'http' && <HttpFields />}
                      {protocol === 'socks' && <SocksFields />}
                      {protocol === 'masque' && <MasqueFields />}

                      {protocol === 'loopback' && <LoopbackFields />}
                      {protocol === 'blackhole' && <BlackholeFields />}
                      {protocol === 'dns' && <DnsFields />}

                      {protocol === 'freedom' && <FreedomFields />}

                      {protocol === 'vless' && reverseTag && (
                        <Controller
                          control={methods.control}
                          name="settings.reverseSniffing"
                          render={({ field }) => (
                            <SniffingField
                              value={field.value}
                              onChange={field.onChange}
                              enableLabel={t('pages.xray.outboundForm.reverseSniffing')}
                            />
                          )}
                        />
                      )}

                      {protocol === 'wireguard' && <WireguardFields />}
                      {protocol === 'amneziawg' && <AmneziawgFields />}
                      {open && activeKey === '1' && protocol === 'openvpn' && (
                        <OpenVPNFields key={formSession} enabled={!!openvpnEnabled} />
                      )}

                      {streamAllowed && network && (
                        <>
                          <Form.Item label={t('transmission')} htmlFor={`${uid}-network`}>
                            <Select
                              id={`${uid}-network`}
                              value={network}
                              onChange={onNetworkChange}
                              options={
                                protocol === 'hysteria'
                                  ? [HYSTERIA_NETWORK_OPTION]
                                  : protocol === 'masque'
                                    ? [MASQUE_NETWORK_OPTION]
                                    : networkOptionsFor(protocol)
                              }
                            />
                          </Form.Item>

                          {network === 'tcp' && <RawForm />}

                          {network === 'kcp' && <KcpForm />}

                          {network === 'ws' && <WsForm />}

                          {network === 'grpc' && <GrpcForm />}

                          {network === 'httpupgrade' && <HttpUpgradeForm />}

                          {network === 'xhttp' && <XhttpForm onXmuxToggle={onXmuxToggle} />}

                          {network === 'hysteria' && <HysteriaForm />}

                          {network === 'xdrive' && <XDriveForm />}

                          {network === 'masque' && <MasqueForm />}
                        </>
                      )}

                      {tlsFlowAllowed && (
                        <FormField label={t('pages.clients.flow')} name={['settings', 'flow']}>
                          <Select
                            allowClear
                            placeholder={t('none')}
                            options={[{ value: '', label: t('none') }, ...FLOW_OPTIONS]}
                          />
                        </FormField>
                      )}

                      {isVisionFlow(flow) && (
                        <>
                          <FormField
                            label={t('pages.xray.outboundForm.visionTestpre')}
                            name={['settings', 'testpre']}
                          >
                            <InputNumber min={0} style={{ width: '100%' }} />
                          </FormField>
                          <Form.Item label={t('pages.inbounds.form.visionTestseed')}>
                            <Space.Compact block>
                              {[0, 1, 2, 3].map((i) => (
                                <FormField key={i} name={['settings', 'testseed', i]} noStyle>
                                  <InputNumber
                                    aria-label={`${t('pages.inbounds.form.visionTestseed')} ${i + 1}`}
                                    min={i % 2}
                                    style={{ width: '25%' }}
                                  />
                                </FormField>
                              ))}
                            </Space.Compact>
                          </Form.Item>
                        </>
                      )}

                      {streamAllowed && network && (
                        <Form.Item label={t('security')}>
                          <Radio.Group
                            value={security}
                            buttonStyle="solid"
                            onChange={(e) => onSecurityChange(e.target.value as string)}
                          >
                            {network !== 'hysteria' && network !== 'masque' && (
                              <Radio.Button value="none">{t('none')}</Radio.Button>
                            )}
                            {tlsAllowed && <Radio.Button value="tls">TLS</Radio.Button>}
                            {realityAllowed && <Radio.Button value="reality">Reality</Radio.Button>}
                          </Radio.Group>
                        </Form.Item>
                      )}

                      {security === 'tls' && tlsAllowed && (
                        <TlsForm open={open} sessionKey={formSession} />
                      )}

                      {security === 'reality' && realityAllowed && <RealityForm />}

                      {((streamAllowed && network) || !streamAllowed || protocol === 'wireguard') &&
                        protocol !== 'openvpn' && (
                          <SockoptForm
                            outboundTags={dialerProxyTags ?? existingTags}
                            disabledTags={disabledTags}
                            warnMissingDialerProxy
                            showDomainStrategy={protocol !== 'freedom'}
                          />
                        )}

                      {protocol !== 'openvpn' && (
                        <Controller
                          control={methods.control}
                          name="streamSettings.finalmask"
                          render={({ field }) => (
                            <FinalMaskField
                              key={`${protocol}:${network}`}
                              value={field.value}
                              onChange={field.onChange}
                              network={network}
                              protocol={protocol}
                              onKcpMtu={(mtu) =>
                                methods.setValue('streamSettings.kcpSettings.mtu', mtu, {
                                  shouldDirty: true,
                                })
                              }
                            />
                          )}
                        />
                      )}

                      <MultiplexForm protocol={protocol} network={network} flow={flow} />
                    </>
                  ),
                },
                {
                  key: '2',
                  label: 'JSON',
                  children: (
                    <Space
                      orientation="vertical"
                      size={10}
                      style={{ width: '100%', marginTop: 10 }}
                    >
                      <Input.Search
                        aria-label={t('pages.clients.link')}
                        value={linkInput}
                        placeholder="vmess:// vless:// trojan:// ss:// socks5:// socks5h:// http:// hysteria2:// wireguard:// masque://"
                        enterButton="Import"
                        loading={importing}
                        onChange={(e) => setLinkInput(e.target.value)}
                        onSearch={importLink}
                      />
                      <JsonEditor
                        value={jsonText}
                        onChange={(next) => {
                          setJsonText(next);
                          setJsonDirty(true);
                        }}
                        minHeight="360px"
                        maxHeight="600px"
                        readOnly={importing}
                      />
                    </Space>
                  ),
                },
              ]}
            />
          </Form>
        </FormProvider>
      </Modal>
    </>
  );
}

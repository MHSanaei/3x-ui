import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, Input, Modal, Select, Space, Switch, message } from 'antd';
import type { InputProps } from 'antd';
import { CloudDownloadOutlined } from '@ant-design/icons';
import { useFormContext, useWatch } from 'react-hook-form';

import { selectTagRender } from '@/components/form';
import { FormField, rhfZodValidate } from '@/components/form/rhf';
import { mergeCertPins, useRemoteCertPin } from '@/hooks/useRemoteCertPin';
import { withHostPort } from '@/lib/hosts/host-port';
import { supportsTcpTlsCertProbe } from '@/lib/xray/protocol-capabilities';
import { CertPinListSchema } from '@/schemas/protocols/security/tls';

import { ALPN_OPTIONS, UTLS_OPTIONS } from '../outbound-form-constants';
import { EchSockoptFields, TlsHandshakeFields, TrustedCaFields } from './tls-client-keys';

const PINNED_CERT_PATH = 'streamSettings.tlsSettings.pinnedPeerCertSha256';

interface PinnedCertInputProps extends InputProps {
  fetchable: boolean;
  fetchDisabled?: boolean;
  fetchDisabledTitle?: string;
  fetching: boolean;
  onFetch: () => void;
}

// FormField hands its value props to this wrapper, so a bad pin still shows its error.
function PinnedCertInput({
  fetchable,
  fetchDisabled = false,
  fetchDisabledTitle,
  fetching,
  onFetch,
  ...inputProps
}: PinnedCertInputProps) {
  const { t } = useTranslation();
  if (!fetchable) return <Input {...inputProps} />;
  return (
    <Space.Compact block>
      <Input {...inputProps} />
      <Button
        icon={<CloudDownloadOutlined aria-hidden />}
        onClick={onFetch}
        loading={fetching}
        disabled={fetchDisabled}
        aria-label={t('pages.inbounds.form.pinFromRemote')}
        title={
          fetchDisabled && fetchDisabledTitle
            ? fetchDisabledTitle
            : t('pages.inbounds.form.pinFromRemote')
        }
      />
    </Space.Compact>
  );
}

interface TlsFormProps {
  open?: boolean;
  sessionKey?: number;
}

function cleanAlpn(value: unknown): string[] {
  return Array.isArray(value)
    ? value.filter((v): v is string => typeof v === 'string' && v.trim() !== '')
    : [];
}

function parseProbePort(value: unknown): number | null {
  if (typeof value === 'string' && value.trim() === '') return null;
  if (typeof value !== 'number' && typeof value !== 'string') return null;
  const port = Number(value);
  return Number.isInteger(port) && port >= 1 && port <= 65535 ? port : null;
}

function outboundCertScopeKey(sessionKey: number, values: Record<string, unknown>): string {
  const settings = (values.settings ?? {}) as Record<string, unknown>;
  const stream = (values.streamSettings ?? {}) as Record<string, unknown>;
  const tls = (stream.tlsSettings ?? {}) as Record<string, unknown>;
  return JSON.stringify([
    sessionKey,
    String(values.protocol ?? ''),
    String(settings.address ?? '').trim(),
    Number(settings.port) || 0,
    String(stream.network ?? ''),
    String(stream.security ?? ''),
    String(tls.serverName ?? '').trim(),
    Array.isArray(tls.alpn) ? tls.alpn : [],
  ]);
}

export default function TlsForm({ open = true, sessionKey = 0 }: TlsFormProps) {
  const { t } = useTranslation();
  const { control, getValues, setValue } = useFormContext();
  const protocol = useWatch({ control, name: 'protocol' }) as string | undefined;
  const address = useWatch({ control, name: 'settings.address' }) as string | undefined;
  const port = useWatch({ control, name: 'settings.port' }) as number | string | undefined;
  const network = useWatch({ control, name: 'streamSettings.network' }) as string | undefined;
  const security = useWatch({ control, name: 'streamSettings.security' }) as string | undefined;
  const serverName = useWatch({ control, name: 'streamSettings.tlsSettings.serverName' }) as
    | string
    | undefined;
  const alpn = useWatch({ control, name: 'streamSettings.tlsSettings.alpn' }) as
    | string[]
    | undefined;
  // Only probe transports where a single TCP TLS handshake represents the dialed destination.
  const fetchable =
    security === 'tls' && supportsTcpTlsCertProbe(protocol, network, cleanAlpn(alpn));
  const portValid = parseProbePort(port) !== null;
  const [messageApi, messageContextHolder] = message.useMessage();
  const [modal, modalContextHolder] = Modal.useModal();
  const [fetching, setFetching] = useState(false);
  const scopeKey = JSON.stringify([
    sessionKey,
    protocol ?? '',
    String(address ?? '').trim(),
    Number(port) || 0,
    network ?? '',
    security ?? '',
    String(serverName ?? '').trim(),
    Array.isArray(alpn) ? alpn : [],
  ]);
  const fetchRemoteCertPins = useRemoteCertPin({
    messageApi,
    modal,
    setLoading: setFetching,
    scopeKey,
    getScopeKey: () => outboundCertScopeKey(sessionKey, getValues() as Record<string, unknown>),
    active: open,
  });

  // xray-core dials the outbound address and sends serverName as SNI (the address when blank).
  const pinFromRemote = async () => {
    const currentProtocol = getValues('protocol') as string | undefined;
    const currentNetwork = getValues('streamSettings.network') as string | undefined;
    const currentSecurity = getValues('streamSettings.security') as string | undefined;
    const currentAlpn = cleanAlpn(getValues('streamSettings.tlsSettings.alpn'));
    if (
      currentSecurity !== 'tls' ||
      !supportsTcpTlsCertProbe(currentProtocol, currentNetwork, currentAlpn)
    ) {
      return;
    }
    const address = String(getValues('settings.address') ?? '').trim();
    if (!address) {
      messageApi.warning(t('pages.xray.outboundForm.addressRequired'));
      return;
    }
    const validPort = parseProbePort(getValues('settings.port'));
    if (validPort === null) {
      messageApi.warning(t('pages.xray.outboundForm.portRequired'));
      return;
    }
    const sni = String(getValues('streamSettings.tlsSettings.serverName') ?? '').trim();
    await fetchRemoteCertPins({ server: withHostPort([address], validPort)[0], sni }, (hashes) => {
      const current = String(getValues(PINNED_CERT_PATH) ?? '')
        .split(',')
        .map((pin) => pin.trim())
        .filter(Boolean);
      setValue(PINNED_CERT_PATH, mergeCertPins(current, hashes).join(','), {
        shouldDirty: true,
        shouldValidate: true,
      });
    });
  };

  return (
    <>
      {messageContextHolder}
      {modalContextHolder}
      <FormField label="SNI" name={['streamSettings', 'tlsSettings', 'serverName']}>
        <Input placeholder={t('pages.xray.outboundForm.serverNamePlaceholder')} />
      </FormField>
      <FormField label="uTLS" name={['streamSettings', 'tlsSettings', 'fingerprint']}>
        <Select
          allowClear
          placeholder={t('none')}
          options={[{ value: '', label: t('none') }, ...UTLS_OPTIONS]}
        />
      </FormField>
      <FormField label="ALPN" name={['streamSettings', 'tlsSettings', 'alpn']}>
        <Select mode="multiple" tagRender={selectTagRender} options={ALPN_OPTIONS} />
      </FormField>
      <TlsHandshakeFields />
      <FormField label="ECH" name={['streamSettings', 'tlsSettings', 'echConfigList']}>
        <Input />
      </FormField>
      <EchSockoptFields />
      <FormField
        label={t('pages.xray.outboundForm.verifyPeerName')}
        name={['streamSettings', 'tlsSettings', 'verifyPeerCertByName']}
      >
        <Input placeholder="cloudflare-dns.com" />
      </FormField>
      <FormField
        label={t('pages.xray.outboundForm.pinnedSha256')}
        name={['streamSettings', 'tlsSettings', 'pinnedPeerCertSha256']}
        rules={{ validate: rhfZodValidate(CertPinListSchema) }}
      >
        <PinnedCertInput
          placeholder={t('pages.inbounds.form.pinnedPeerCertSha256Placeholder')}
          fetchable={fetchable}
          fetchDisabled={!portValid}
          fetchDisabledTitle={t('pages.xray.outboundForm.portRequired')}
          fetching={fetching}
          onFetch={() => void pinFromRemote()}
        />
      </FormField>
      <FormField
        label={t('pages.xray.outboundForm.useSystemCA')}
        name={['streamSettings', 'tlsSettings', 'useSystemCA']}
        valueProp="checked"
      >
        <Switch />
      </FormField>
      <TrustedCaFields />
    </>
  );
}

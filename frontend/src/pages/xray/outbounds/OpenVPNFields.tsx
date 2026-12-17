import { Alert, Button, Form, Input, Segmented, Select, Switch, Upload, message } from 'antd';
import { useEffect, useRef, useState } from 'react';
import { useFormContext } from 'react-hook-form';
import { useTranslation } from 'react-i18next';

import FormField from '@/components/form/rhf/FormField';
import { OpenVPNPreflightReportSchema } from '@/generated/zod';
import type { OpenVPNFinding, OpenVPNPreflightReport } from '@/generated/types';
import type { OutboundFormValues } from '@/schemas/forms/outbound-form';
import { EXPRESSVPN_MANUAL, MAX_OPENVPN_PROFILE_BYTES } from '@/schemas/protocols/outbound/openvpn';
import { HttpUtil } from '@/utils';

const expressDirectives = new Set([
  'fast-io',
  'comp-lzo',
  'fragment',
  'ns-cert-type',
  'mssfix',
  'route-delay',
  'route-method',
  'sndbuf',
  'rcvbuf',
]);

export default function OpenVPNFields({ enabled }: { enabled: boolean }) {
  const { t } = useTranslation();
  const form = useFormContext<OutboundFormValues>();
  const [mode, setMode] = useState<'paste' | 'file'>('paste');
  const [messages, holder] = message.useMessage();
  const [checking, setChecking] = useState(false);
  const [report, setReport] = useState<OpenVPNPreflightReport>();
  const request = useRef<AbortController | null>(null);
  const uploadRevision = useRef(0);
  const { watch } = form;

  useEffect(() => {
    function cancelPendingWork() {
      request.current?.abort();
      uploadRevision.current++;
    }
    const subscription = watch((_values, { name }) => {
      if (name === 'settings.profile' || name === 'settings' || !name) uploadRevision.current++;
      if (!name || name === 'settings' || name.startsWith('settings.')) {
        request.current?.abort();
        setChecking(false);
        setReport(undefined);
      }
    });
    return () => {
      subscription.unsubscribe();
      cancelPendingWork();
    };
  }, [watch]);

  async function inspect() {
    const values = form.getValues();
    if (values.protocol !== 'openvpn') return;
    const { profile, username, password, profileMode } = values.settings;
    if (!profile.trim() || new TextEncoder().encode(profile).length > MAX_OPENVPN_PROFILE_BYTES) {
      messages.error(t('pages.xray.openvpnInvalidProfile'));
      return;
    }
    request.current?.abort();
    const controller = new AbortController();
    request.current = controller;
    setReport(undefined);
    setChecking(true);
    const response = await HttpUtil.post(
      '/panel/api/xray/openvpnPreflight',
      { profile, username, password, profileMode },
      { headers: { 'Content-Type': 'application/json' }, signal: controller.signal, silent: true },
    );
    if (controller.signal.aborted) return;
    request.current = null;
    setChecking(false);
    const parsed = OpenVPNPreflightReportSchema.safeParse(response.obj);
    if (response.success && parsed.success) {
      setReport(parsed.data);
    } else {
      messages.error(t('pages.xray.openvpnImport.requestFailed'));
    }
  }

  function findingText(entry: OpenVPNFinding) {
    const classification =
      entry.capability === 'policy-disabled'
        ? t('pages.xray.openvpnImport.policyDisabled')
        : entry.capability === 'rejected'
          ? t('pages.xray.openvpnImport.rejected')
          : undefined;
    const prefix = [
      entry.line > 0 ? t('pages.xray.openvpnImport.line', { count: entry.line }) : undefined,
      entry.directive,
      entry.code,
    ]
      .filter(Boolean)
      .join(' · ');
    let remediation = t('pages.xray.openvpnImport.review');
    if (entry.capability === 'ignored') {
      remediation = t('pages.xray.openvpnImport.ignored');
    } else if (entry.code?.includes('credentials')) {
      remediation = t('pages.xray.openvpnImport.credentials');
    } else if (entry.code === 'invalid_profile_mode') {
      remediation = t('pages.xray.openvpnImport.chooseMode');
    } else if (
      entry.code === 'unsupported_directive' &&
      entry.directive &&
      expressDirectives.has(entry.directive) &&
      form.getValues('settings.profileMode') !== EXPRESSVPN_MANUAL
    ) {
      remediation = t('pages.xray.openvpnImport.useExpress');
    }
    return (
      <>
        {prefix && <code>{prefix}</code>} {classification && <strong>{classification}. </strong>}
        {remediation}
      </>
    );
  }

  const findings = report?.entries.filter((entry) => entry.capability !== 'supported') ?? [];
  const terminal = report?.terminal;
  const showTerminal =
    terminal &&
    !findings.some(
      (entry) =>
        entry.line === terminal.line &&
        entry.directive === terminal.directive &&
        entry.code === terminal.code,
    );

  return (
    <>
      {holder}
      <FormField
        name="settings.profileMode"
        label={t('pages.xray.openvpnImport.mode')}
        extra={t('pages.xray.openvpnImport.boundary')}
        transform={{ input: (value) => value ?? '' }}
      >
        <Select
          options={[
            { label: t('pages.xray.openvpnImport.generic'), value: '' },
            { label: t('pages.xray.openvpnImport.express'), value: EXPRESSVPN_MANUAL },
          ]}
        />
      </FormField>
      <Form.Item label={t('pages.xray.openvpnInput')}>
        <Segmented<'paste' | 'file'>
          options={[
            { label: t('pages.xray.openvpnPaste'), value: 'paste' },
            { label: t('pages.xray.openvpnUpload'), value: 'file' },
          ]}
          value={mode}
          onChange={(next) => {
            uploadRevision.current++;
            setMode(next);
          }}
        />
      </Form.Item>
      {mode === 'file' && (
        <Form.Item>
          <Upload.Dragger
            accept=".ovpn"
            maxCount={1}
            showUploadList={false}
            beforeUpload={async (file) => {
              const revision = ++uploadRevision.current;
              if (
                !file.name.toLowerCase().endsWith('.ovpn') ||
                file.size > MAX_OPENVPN_PROFILE_BYTES
              ) {
                messages.error(t('pages.xray.openvpnInvalidProfile'));
                return Upload.LIST_IGNORE;
              }
              try {
                const text = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(
                  await file.arrayBuffer(),
                );
                if (revision !== uploadRevision.current) return Upload.LIST_IGNORE;
                if (!text.trim() || form.getValues('protocol') !== 'openvpn') {
                  messages.error(t('pages.xray.openvpnInvalidProfile'));
                } else {
                  form.setValue('settings.profile', text, {
                    shouldDirty: true,
                    shouldValidate: true,
                  });
                }
              } catch {
                if (revision === uploadRevision.current) {
                  messages.error(t('pages.xray.openvpnInvalidProfile'));
                }
              }
              return Upload.LIST_IGNORE;
            }}
          >
            {t('pages.xray.openvpnChooseFile')}
          </Upload.Dragger>
        </Form.Item>
      )}
      <FormField name="settings.profile" label={t('pages.xray.openvpnProfile')}>
        <Input.TextArea rows={7} autoComplete="off" spellCheck={false} />
      </FormField>
      <Form.Item>
        <Button disabled={!enabled} loading={checking} onClick={() => void inspect()}>
          {t('pages.xray.openvpnImport.check')}
        </Button>
      </Form.Item>
      {report && (
        <Alert
          showIcon
          type={report.validated ? (findings.length ? 'warning' : 'success') : 'error'}
          title={t(
            report.validated
              ? 'pages.xray.openvpnImport.valid'
              : 'pages.xray.openvpnImport.invalid',
          )}
          description={
            terminal?.code === 'wireguard_profile_detected' ? (
              t('pages.xray.openvpnImport.wireguardProfileDetected')
            ) : (
              <>
                {t(
                  report.inspected
                    ? 'pages.xray.openvpnImport.inspected'
                    : 'pages.xray.openvpnImport.incomplete',
                )}
                {report.truncated && <div>{t('pages.xray.openvpnImport.truncated')}</div>}
                {(findings.length > 0 || showTerminal) && (
                  <ul style={{ maxHeight: 240, overflow: 'auto', overflowWrap: 'anywhere' }}>
                    {findings.map((entry, index) => (
                      <li key={`${entry.line}-${entry.directive}-${entry.code}-${index}`}>
                        {findingText(entry)}
                      </li>
                    ))}
                    {showTerminal && <li>{findingText(terminal)}</li>}
                  </ul>
                )}
              </>
            )
          }
        />
      )}
      <FormField name="settings.username" label={t('username')}>
        <Input autoComplete="off" />
      </FormField>
      <FormField name="settings.password" label={t('password')}>
        <Input.Password autoComplete="new-password" allowClear />
      </FormField>
      <FormField
        name="settings.disabled"
        label={t('pages.xray.openvpnDisabled')}
        valueProp="checked"
      >
        <Switch />
      </FormField>
    </>
  );
}

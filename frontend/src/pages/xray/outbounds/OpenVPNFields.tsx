import { Alert, Button, Form, Input, Segmented, Switch, Upload, message } from 'antd';
import { useEffect, useRef, useState } from 'react';
import { useFormContext } from 'react-hook-form';
import { useTranslation } from 'react-i18next';

import FormField from '@/components/form/rhf/FormField';
import { OpenVPNPreflightReportSchema } from '@/generated/zod';
import type { OpenVPNFinding, OpenVPNPreflightReport } from '@/generated/types';
import type { OutboundFormValues } from '@/schemas/forms/outbound-form';
import {
  MAX_OPENVPN_PROFILE_BYTES,
  normalizeOpenVPNServerName,
} from '@/schemas/protocols/outbound/openvpn';
import { HttpUtil } from '@/utils';

const UNLABELLED_WRAPPER_COL = { md: { span: 14, offset: 8 } };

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
    const { profile, username, password, serverName } = values.settings;
    if (!profile.trim() || new TextEncoder().encode(profile).length > MAX_OPENVPN_PROFILE_BYTES) {
      messages.error(t('pages.xray.openvpnInvalidProfile'));
      return;
    }
    const parsedServerName = normalizeOpenVPNServerName(serverName);
    if (!parsedServerName.valid) {
      messages.error(t('pages.xray.openvpnImport.invalidServerName'));
      return;
    }
    request.current?.abort();
    const controller = new AbortController();
    request.current = controller;
    setReport(undefined);
    setChecking(true);
    const response = await HttpUtil.post(
      '/panel/api/xray/openvpnPreflight',
      {
        profile,
        username,
        password,
        ...(parsedServerName.value ? { serverName: parsedServerName.value } : {}),
      },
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
    } else if (entry.code === 'invalid_server_name') {
      remediation = t('pages.xray.openvpnImport.invalidServerName');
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
        <Form.Item wrapperCol={UNLABELLED_WRAPPER_COL}>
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
      <Form.Item wrapperCol={UNLABELLED_WRAPPER_COL}>
        <Button disabled={!enabled} loading={checking} onClick={() => void inspect()}>
          {t('pages.xray.openvpnImport.check')}
        </Button>
      </Form.Item>
      {report && (
        <Form.Item wrapperCol={UNLABELLED_WRAPPER_COL}>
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
        </Form.Item>
      )}
      <FormField name="settings.username" label={t('username')}>
        <Input autoComplete="off" />
      </FormField>
      <FormField name="settings.password" label={t('password')}>
        <Input.Password autoComplete="new-password" allowClear />
      </FormField>
      <FormField
        name="settings.serverName"
        label={t('pages.xray.openvpnImport.serverName')}
        extra={t('pages.xray.openvpnImport.serverNameHint')}
        transform={{ input: (value) => value ?? '' }}
      >
        <Input autoComplete="off" />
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

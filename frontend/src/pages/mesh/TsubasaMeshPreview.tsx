import { useEffect, useRef, useState } from 'react';
import { Alert, Button, Card, Input, InputNumber, Modal, Space, Tag } from 'antd';
import { useTranslation } from 'react-i18next';
import { getMeshStatus, mutateMesh, type MeshInvitation, type MeshStatus } from '@/api/tsubasaMesh';

type Action = Parameters<typeof mutateMesh>[0];

// The owner lifecycle must explicitly admit this surface before it is mounted.
export default function TsubasaMeshPreview({ admitted }: { admitted: boolean }) {
  return admitted ? <MeshPanel /> : null;
}

function MeshPanel() {
  const { t } = useTranslation();
  const [status, setStatus] = useState<MeshStatus | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  const [invitation, setInvitation] = useState<MeshInvitation | null>(null);
  const [port, setPort] = useState<number | null>(null);
  const [confirm, setConfirm] = useState<Action | null>(null);
  const active = useRef<AbortController | null>(null);
  useEffect(() => () => active.current?.abort(), []);

  // Explicit refresh only; don't poll or cache state in shared query storage.
  async function run(action?: Action) {
    if (active.current || invitation) return;
    const controller = new AbortController();
    active.current = controller;
    setBusy(true);
    setError(false);
    setConfirmed(false);
    setStatus(null);
    try {
      if (action) {
        const result = await mutateMesh(action, controller.signal);
        if (!controller.signal.aborted) {
          setInvitation(result);
          setConfirmed(true);
        }
      } else {
        const result = await getMeshStatus(controller.signal);
        if (!controller.signal.aborted) setStatus(result);
      }
    } catch {
      if (!controller.signal.aborted) setError(true);
    } finally {
      if (active.current === controller) {
        active.current = null;
        if (!controller.signal.aborted) setBusy(false);
      }
    }
  }

  const map = status?.available ? status.map : null;
  return (
    <Card title={t('pages.mesh.title')}>
      <Space orientation="vertical" style={{ display: 'flex' }}>
        <Alert type="info" title={t('pages.mesh.help')} />
        <Button loading={busy} disabled={!!invitation} onClick={() => void run()}>
          {t('refresh')}
        </Button>
        {error && <Alert type="error" title={t('pages.mesh.uncertain')} />}
        {confirmed && !invitation && <Alert type="success" title={t('done')} />}
        {!busy && !confirmed && !error && !map && <Tag>{t('pages.mesh.unavailable')}</Tag>}
        {map && (
          <>
            <Tag color="blue">{t('pages.mesh.localMap')}</Tag>
            {map.nodes.map((node) => (
              <div key={node.id}>
                <Space wrap>
                  <strong>{node.name}</strong>
                  <span>{node.id}</span>
                  <Tag>{node.role}</Tag>
                  {node.local && <Tag>{t('pages.mesh.localMap')}</Tag>}
                  <Tag>
                    {t(
                      node.revoked
                        ? 'pages.mesh.revoked'
                        : node.active
                          ? 'pages.mesh.active'
                          : 'pages.mesh.inactive',
                    )}
                  </Tag>
                  {node.sharedTcpPort && <Tag>TCP {node.sharedTcpPort}</Tag>}
                  {!node.local && node.active && !node.revoked && (
                    <Button danger onClick={() => setConfirm({ kind: 'revoke', nodeId: node.id })}>
                      {t('pages.mesh.revoke')}
                    </Button>
                  )}
                </Space>
              </div>
            ))}
            {map.pending.map((pending) => (
              <div key={pending.id}>
                <Tag>{t('pages.mesh.pending')}</Tag> {pending.id} {pending.role}{' '}
                {pending.sharedTcpPort && `TCP ${pending.sharedTcpPort}`} {pending.expiresAt}
              </div>
            ))}
            <Button
              disabled={map.pending.length > 0}
              onClick={() => setConfirm({ kind: 'inviteRelay' })}
            >
              {t('pages.mesh.inviteRelay')}
            </Button>
            <label htmlFor="mesh-service-port">{t('pages.mesh.port')}</label>
            <InputNumber
              id="mesh-service-port"
              min={1}
              max={65535}
              precision={0}
              value={port}
              onChange={setPort}
            />
            <Button
              disabled={
                map.pending.length > 0 ||
                port === null ||
                !Number.isInteger(port) ||
                port < 1 ||
                port > 65535
              }
              onClick={() => port !== null && setConfirm({ kind: 'shareTCP', port })}
            >
              {t('pages.mesh.shareTCP')}
            </Button>
          </>
        )}
      </Space>
      <Modal
        open={confirm !== null}
        title={t('confirm')}
        okText={t('confirm')}
        cancelText={t('cancel')}
        onCancel={() => setConfirm(null)}
        onOk={() => {
          if (!confirm) return;
          const action = confirm;
          setConfirm(null);
          void run(action);
        }}
      >
        {confirm?.kind === 'revoke' ? (
          <>
            {t('pages.mesh.revokeHelp')} {confirm.nodeId}
          </>
        ) : (
          t('pages.mesh.invitationHelp')
        )}
        {confirm?.kind === 'shareTCP' && <div>TCP {confirm.port}</div>}
      </Modal>
      {invitation && (
        <Modal
          open
          title={t('pages.mesh.secret')}
          footer={<Button onClick={() => setInvitation(null)}>{t('close')}</Button>}
          closable={false}
          mask={{ closable: false }}
          keyboard={false}
        >
          <Alert type="warning" title={t('pages.mesh.secretHelp')} />
          <Input.TextArea
            readOnly
            value={invitation.line}
            autoSize={{ minRows: 3, maxRows: 8 }}
            aria-label={t('pages.mesh.secret')}
            autoComplete="off"
            spellCheck={false}
          />
          <div>{invitation.expiresAt}</div>
        </Modal>
      )}
    </Card>
  );
}

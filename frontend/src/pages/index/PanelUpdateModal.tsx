import { useEffect, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Alert, Button, Empty, Modal, Radio, Select, Space, Spin, Tag, Tooltip } from 'antd';
import { CloudDownloadOutlined, RollbackOutlined } from '@ant-design/icons';

import { HttpUtil, PromiseUtil } from '@/utils';
import { formatPanelVersion } from '@/lib/panel-version';
import type { PanelUpdateStatus } from '@/generated/types';
import './VersionModal.css';

type UpdateOutcome = 'success' | 'failed' | 'timeout';

export interface RepoBuild {
  commit: string;
  sourceCommit?: string;
  version: string;
  message?: string;
  builtAt?: string;
  archive?: string;
  sha256?: string;
  size?: number;
  bundle?: string;
  bundleSha256?: string;
  bundleSize?: number;
}

export interface RepoUpdateInfo {
  repo: string;
  currentBranch: string;
  currentCommit: string;
  currentVersion: string;
  selectedBranch: string;
  branches: string[];
  builds: RepoBuild[];
  latest?: RepoBuild;
  updateAvailable: boolean;
  previous?: { version: string; commit: string; branch: string };
  rollbackAvailable: boolean;
  backups: { name: string; size: number; createdAt: number }[];
  backupLimit: number;
  backupDir: string;
  warnings?: string[];
}

export interface PanelUpdateInfo {
  channel?: string;
  currentVersion: string;
  latestVersion: string;
  currentCommit?: string;
  latestCommit?: string;
  updateAvailable: boolean;
  officialUpdateAvailable?: boolean;
  repo?: RepoUpdateInfo;
  repoError?: string;
}

interface BusyEvent {
  busy: boolean;
  tip?: string;
}

const EMPTY_BUILDS: RepoBuild[] = [];
const EMPTY_BRANCHES: string[] = [];
const EMPTY_BACKUPS: RepoUpdateInfo['backups'] = [];

interface PanelUpdateModalProps {
  open: boolean;
  info: PanelUpdateInfo;
  onClose: () => void;
  onBusy: (e: BusyEvent) => void;
}

function buildIdentity(build: RepoBuild): string {
  return build.sourceCommit || build.commit;
}

function isInstalled(build: RepoBuild, current: string): boolean {
  if (!current) return false;
  const identity = buildIdentity(build);
  return identity.startsWith(current) || current.startsWith(identity);
}

function defaultSelectedCommit(repo?: RepoUpdateInfo): string {
  if (!repo) return '';
  const installed = (repo.builds ?? EMPTY_BUILDS).find((build) =>
    isInstalled(build, repo.currentCommit),
  );
  return installed?.commit ?? repo.latest?.commit ?? repo.currentCommit ?? '';
}

export default function PanelUpdateModal({ open, info, onClose, onBusy }: PanelUpdateModalProps) {
  const { t } = useTranslation();
  const [modal, contextHolder] = Modal.useModal();
  const [repo, setRepo] = useState<RepoUpdateInfo | undefined>(info.repo);
  const [loading, setLoading] = useState(false);
  const [selectedCommit, setSelectedCommit] = useState(() => defaultSelectedCommit(info.repo));

  useEffect(() => {
    if (!open || info.repo) return;
    let cancelled = false;
    // oxlint-disable-next-line react/set-state-in-effect -- loading covers the open refresh
    setLoading(true);
    void (async () => {
      try {
        const msg = await Promise.race([
          HttpUtil.get<PanelUpdateInfo>(
            `/panel/api/server/getPanelUpdateInfo?_=${Date.now()}`,
            undefined,
            { silent: true, timeout: 8000 },
          ),
          PromiseUtil.sleep(8500).then(() => null),
        ]);
        if (cancelled || !msg?.success || !msg.obj?.repo) return;
        setRepo(msg.obj.repo);
        setSelectedCommit(defaultSelectedCommit(msg.obj.repo));
      } finally {
        if (!cancelled) setLoading(false);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [open, info.repo]);

  const builds = repo?.builds ?? EMPTY_BUILDS;
  const branches = repo?.branches ?? EMPTY_BRANCHES;
  const backups = repo?.backups ?? EMPTY_BACKUPS;
  const current = repo?.currentCommit ?? '';
  const latest = repo?.latest;
  const latestIsCurrent = !!latest && isInstalled(latest, current);
  const updateAvailable = !!latest && !latestIsCurrent;
  const selectedBuild = useMemo(
    () => builds.find((build) => build.commit === selectedCommit),
    [builds, selectedCommit],
  );
  const canInstallSelected = !!selectedBuild && !isInstalled(selectedBuild, current);

  async function readUpdateStatus(): Promise<PanelUpdateStatus | undefined> {
    try {
      const msg = await HttpUtil.get<PanelUpdateStatus>(
        `/panel/api/server/getUpdateStatus?_=${Date.now()}`,
        undefined,
        { silent: true, timeout: 2000 },
      );
      return msg?.obj ?? undefined;
    } catch {
      return undefined;
    }
  }

  async function pollAfterLostResponse(previousRunId: string): Promise<UpdateOutcome | 'idle'> {
    const started = Date.now();
    let changed = false;
    while (Date.now() - started < 10 * 60_000) {
      const status = await readUpdateStatus();
      if (status?.runId && status.runId !== previousRunId) {
        changed = true;
        if (status.state === 'success') return 'success';
        if (status.state === 'failed') return 'failed';
      }
      // The panel answered with the old status and no update started.
      if (status && !changed && Date.now() - started > 10_000) return 'idle';
      await PromiseUtil.sleep(2000);
    }
    return 'timeout';
  }

  async function pollUpdateStatus(expectedRunId: string): Promise<UpdateOutcome> {
    await PromiseUtil.sleep(5000);
    const deadline = Date.now() + 90_000;
    while (Date.now() < deadline) {
      try {
        const msg = await HttpUtil.get<PanelUpdateStatus>(
          `/panel/api/server/getUpdateStatus?_=${Date.now()}`,
          undefined,
          { silent: true, timeout: 2000 },
        );
        const status = msg?.obj ?? undefined;
        if (status?.runId === expectedRunId) {
          if (status.state === 'success') return 'success';
          if (status.state === 'failed') return 'failed';
        }
      } catch {
        /* still restarting */
      }
      await PromiseUtil.sleep(2000);
    }
    return 'timeout';
  }

  function showUpdateOutcome(outcome: Exclude<UpdateOutcome, 'success'>, fallback?: string) {
    modal[outcome === 'failed' ? 'error' : 'warning']({
      title: t(
        outcome === 'failed'
          ? 'pages.index.panelUpdateFailedTitle'
          : 'pages.index.panelUpdateUnknownTitle',
      ),
      content:
        fallback ||
        t(
          outcome === 'failed'
            ? 'pages.index.panelUpdateFailedDesc'
            : 'pages.index.panelUpdateUnknownDesc',
        ),
      okText: t('refresh'),
      onOk: () => window.location.reload(),
    });
  }

  async function reloadAfterUpdate() {
    await PromiseUtil.sleep(800);
    window.location.reload();
  }

  async function runPanelUpdate(payload: Record<string, string>) {
    const tip = t('pages.index.dontRefresh');
    onClose();
    onBusy({ busy: true, tip });
    const previous = await readUpdateStatus();
    const previousRunId = previous?.runId ?? '';
    const result = await HttpUtil.post<{ runId: string }>(
      '/panel/api/server/updatePanel',
      payload,
      { silent: true },
    );
    if (!result?.success) {
      const networkFailure = /failed to fetch|network error|load failed|timeout/i.test(
        result?.msg ?? '',
      );
      if (!networkFailure || !previousRunId) {
        onBusy({ busy: false });
        showUpdateOutcome('failed', result?.msg);
        return;
      }
      const recovered = await pollAfterLostResponse(previousRunId);
      onBusy({ busy: false });
      if (recovered === 'success') {
        await reloadAfterUpdate();
        return;
      }
      showUpdateOutcome(recovered === 'failed' ? 'failed' : 'timeout');
      return;
    }
    const outcome = await pollUpdateStatus(result.obj?.runId ?? '');
    onBusy({ busy: false });
    if (outcome === 'success') {
      await reloadAfterUpdate();
      return;
    }
    showUpdateOutcome(outcome);
  }

  function confirmUpdate(build: RepoBuild) {
    modal.confirm({
      title: t('pages.index.panelUpdateDialog'),
      content: t('pages.index.panelUpdateDialogDesc').replace(
        '#version#',
        `${build.version} (${buildIdentity(build).slice(0, 7)})`,
      ),
      okText: t('confirm'),
      cancelText: t('cancel'),
      onOk: () => {
        void runPanelUpdate({ branch: repo?.selectedBranch ?? '', commit: build.commit });
      },
    });
  }

  function confirmRollback() {
    modal.confirm({
      title: t('pages.index.rollbackDialog'),
      content: t('pages.index.rollbackDialogDesc'),
      okText: t('confirm'),
      cancelText: t('cancel'),
      okButtonProps: { danger: true },
      onOk: () => {
        void runPanelUpdate({ action: 'rollback' });
      },
    });
  }

  async function changeBranch(branch: string) {
    setLoading(true);
    try {
      const msg = await Promise.race([
        HttpUtil.get<PanelUpdateInfo>(
          `/panel/api/server/getPanelUpdateInfo?branch=${encodeURIComponent(branch)}&_=${Date.now()}`,
          undefined,
          { silent: true, timeout: 8000 },
        ),
        PromiseUtil.sleep(8500).then(() => null),
      ]);
      if (msg?.success && msg.obj?.repo) {
        setRepo(msg.obj.repo);
        setSelectedCommit(defaultSelectedCommit(msg.obj.repo));
      }
    } finally {
      setLoading(false);
    }
  }

  const officialAvailable = !!(info.officialUpdateAvailable ?? info.updateAvailable);
  const warnings = [...(info.repoError ? [info.repoError] : []), ...(repo?.warnings ?? [])];

  return (
    <>
      {contextHolder}
      <Modal open={open} title={t('pages.index.updatePanel')} footer={null} onCancel={onClose}>
        {officialAvailable && (
          <Alert
            type="info"
            className="mb-12"
            showIcon
            title={t('pages.index.officialUpdateNotice', {
              version: formatPanelVersion(info.latestVersion),
            })}
          />
        )}

        {warnings.map((warning) => (
          <Alert key={warning} type="warning" className="mb-12" showIcon title={warning} />
        ))}

        {!repo ? (
          loading ? (
            <div style={{ display: 'flex', justifyContent: 'center', padding: 24 }}>
              <Spin />
            </div>
          ) : (
            <Alert
              type="warning"
              showIcon
              title={t(
                info.repoError ? 'pages.index.repoUnavailable' : 'pages.index.repoUnsupported',
              )}
            />
          )
        ) : (
          <>
            <div className="panel-update-version-list">
              <div className="panel-update-version-list-item">
                <span>{t('pages.index.branch')}</span>
                <Select
                  aria-label={t('pages.index.branch')}
                  value={repo.selectedBranch}
                  loading={loading}
                  disabled={loading}
                  style={{ minWidth: 220 }}
                  options={branches.map((branch) => ({ value: branch, label: branch }))}
                  onChange={(branch) => void changeBranch(branch)}
                />
              </div>
              <div className="panel-update-version-list-item">
                <span>{t('pages.index.currentBuild')}</span>
                <Tag color="green">
                  {formatPanelVersion(repo.currentVersion)}
                  {repo.currentCommit ? ` · ${repo.currentCommit.slice(0, 7)}` : ''}
                </Tag>
              </div>
              <div className="panel-update-version-list-item">
                <span>{t('pages.index.backups')}</span>
                <Tooltip title={repo.backupDir}>
                  <Tag>
                    {backups.length} / {repo.backupLimit}
                  </Tag>
                </Tooltip>
              </div>
              <div className="panel-update-version-list-item">
                <span>{t('pages.index.backupDir', { dir: repo.backupDir })}</span>
              </div>
            </div>

            <div className="repo-builds">
              {builds.length === 0 ? (
                <Empty description={t('pages.index.noBuilds')} />
              ) : (
                <Radio.Group
                  value={selectedCommit}
                  onChange={(event) => setSelectedCommit(event.target.value as string)}
                  style={{ width: '100%' }}
                >
                  <Space direction="vertical" style={{ width: '100%' }}>
                    {builds.map((build) => {
                      const installed = isInstalled(build, repo.currentCommit);
                      return (
                        <Radio key={build.commit} value={build.commit} style={{ width: '100%' }}>
                          <Space wrap>
                            <Tag color={installed ? 'green' : 'default'}>
                              {installed
                                ? t('pages.index.currentBuild')
                                : formatPanelVersion(build.version)}
                            </Tag>
                            <span className="ov-mono">{buildIdentity(build).slice(0, 7)}</span>
                            {build.message && <span>{build.message}</span>}
                          </Space>
                        </Radio>
                      );
                    })}
                  </Space>
                </Radio.Group>
              )}
            </div>

            <div className="panel-update-actions-row">
              <Button
                disabled={!canInstallSelected}
                onClick={() => selectedBuild && confirmUpdate(selectedBuild)}
              >
                {t('pages.index.installBuild')}
              </Button>
              <Button
                type="primary"
                icon={<CloudDownloadOutlined aria-hidden />}
                disabled={!updateAvailable || !latest}
                onClick={() => latest && confirmUpdate(latest)}
              >
                {t('pages.index.updateToLatest')}
              </Button>
              <Button
                danger
                icon={<RollbackOutlined aria-hidden />}
                disabled={!repo.rollbackAvailable}
                onClick={confirmRollback}
              >
                {t('pages.index.rollbackPanel')}
              </Button>
            </div>
          </>
        )}
      </Modal>
    </>
  );
}

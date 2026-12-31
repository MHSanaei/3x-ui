import { useCallback, useEffect, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useLocation, useNavigate } from 'react-router';
import {
  Alert,
  Button,
  Card,
  Col,
  ConfigProvider,
  FloatButton,
  Layout,
  message,
  Radio,
  Result,
  Row,
  Space,
  Spin,
} from 'antd';

import { useMasterRules } from '@/api/queries/useMasterRouting';
import { useTheme } from '@/hooks/useTheme';
import { useMediaQuery } from '@/hooks/useMediaQuery';
import { useUnsavedChangesGuard, type NavigationPredicate } from '@/hooks/useUnsavedChangesGuard';
import { useXraySetting } from '@/hooks/useXraySetting';
import type { XraySettingsValue } from '@/hooks/useXraySetting';
import { XRAY_ROUTE_PATHS } from '@/routes/panelRoutes';
import AppSidebar from '@/layouts/AppSidebar';
import { JsonEditor } from '@/components/form';
import { parseJsonArray, parseTemplateJson } from '@/lib/xray/json-error';
import { setMessageInstance } from '@/utils/messageBus';

import { BasicsTab } from './basics';
import { propagateOutboundTagRename } from './basics/helpers';
import { applyOutboundDeletion, emptyImpact, planOutboundDeletion } from './reference-cleanup';
import { RoutingTab } from './routing';
import { OutboundsTab } from './outbounds';
import { BalancersTab } from './balancers';
import {
  cleanupOrphanedBalancerLoopbacks,
  ensureMissingBalancerLoopbacks,
  detectBalancerCycles,
} from './balancers/balancer-loopback';
import { DnsTab } from './dns';
import { WarpModal, NordModal, PiaModal } from './overrides';
import { keepOutboundSwitch } from '@/lib/xray/outbound-availability';
import './XrayPage.css';

const SECTION_SLUGS = ['basic', 'routing', 'outbound', 'balancer', 'dns', 'advanced'];

type AdvKey = 'xraySetting' | 'inboundSettings' | 'outboundSettings' | 'routingRuleSettings';

const ADVANCED_JSON = 'Advanced JSON';

interface AdvancedDraft {
  text: string;
  error: string;
  base: XraySettingsValue | null;
}

export default function XrayPage() {
  const { t } = useTranslation();
  const { isDark, isUltra, antdThemeConfig } = useTheme();
  const { isMobile } = useMediaQuery();
  const [messageApi, messageContextHolder] = message.useMessage();
  useEffect(() => {
    setMessageInstance(messageApi);
  }, [messageApi]);
  const xs = useXraySetting();
  const {
    fetched,
    spinning,
    saveDisabled,
    fetchError,
    xraySetting,
    setXraySetting,
    templateSettings,
    setTemplateSettings,
    outboundTestUrl,
    setOutboundTestUrl,
    inboundTags,
    clientReverseTags,
    externalOutbounds,
    subscriptionOutbounds,
    subscriptionOutboundTags,
    outboundsTraffic,
    outboundTestStates,
    testingAll,
    fetchAll,
    resetOutboundsTraffic,
    testOutbound,
    testAllOutbounds,
    saveAll,
    resetToDefault,
  } = xs;

  const masterRules = useMasterRules();
  const [warpOpen, setWarpOpen] = useState(false);
  const [nordOpen, setNordOpen] = useState(false);
  const [piaOpen, setPiaOpen] = useState(false);
  const [advSettings, setAdvSettings] = useState<AdvKey>('xraySetting');
  // What the open partial view holds while it does not read; an edit elsewhere replaces it.
  const [advDraft, setAdvDraft] = useState<AdvancedDraft | null>(null);
  const unreadDraft = advDraft?.base === templateSettings ? advDraft : null;
  const dirty = !saveDisabled || unreadDraft !== null;
  const location = useLocation();
  const navigate = useNavigate();
  const shouldBlockNavigation = useCallback<NavigationPredicate>(
    ({ currentLocation, nextLocation }) =>
      currentLocation.pathname !== nextLocation.pathname &&
      !(
        XRAY_ROUTE_PATHS.has(currentLocation.pathname) &&
        XRAY_ROUTE_PATHS.has(nextLocation.pathname)
      ),
    [],
  );
  const { modalHolder: unsavedModalHolder, confirmLeave } = useUnsavedChangesGuard({
    dirty,
    shouldBlock: shouldBlockNavigation,
  });
  const pathSection =
    location.pathname === '/outbound'
      ? 'outbound'
      : location.pathname === '/routing'
        ? 'routing'
        : '';
  const sectionSlug = pathSection || location.hash.replace(/^#/, '');
  const activeSection = SECTION_SLUGS.includes(sectionSlug) ? sectionSlug : 'basic';

  const mutate = useCallback(
    (mutator: (next: XraySettingsValue) => void) => {
      setTemplateSettings((prev) => {
        if (!prev) return prev;
        const clone = JSON.parse(JSON.stringify(prev)) as XraySettingsValue;
        mutator(clone);
        return clone;
      });
    },
    [setTemplateSettings],
  );

  function onAddOutbound(outbound: Record<string, unknown>) {
    mutate((tt) => {
      if (!Array.isArray(tt.outbounds)) tt.outbounds = [];
      tt.outbounds.push(outbound as never);
    });
  }
  function onResetOutbound(payload: {
    index: number;
    outbound: Record<string, unknown>;
    oldTag?: string;
    newTag?: string;
  }) {
    mutate((tt) => {
      if (!tt.outbounds || payload.index < 0) return;
      tt.outbounds[payload.index] = keepOutboundSwitch(
        tt.outbounds[payload.index],
        payload.outbound,
      ) as never;
      if (payload.oldTag && payload.newTag) {
        propagateOutboundTagRename(tt, payload.oldTag, payload.newTag, externalOutbounds);
      }
    });
  }
  const outboundIndexOf = (tt: XraySettingsValue, tag: string) =>
    (tt.outbounds ?? []).findIndex((o) => o?.tag === tag);
  function planRemoveOutboundByTag(tag: string) {
    return templateSettings
      ? planOutboundDeletion(
          templateSettings,
          outboundIndexOf(templateSettings, tag),
          externalOutbounds,
          masterRules,
        )
      : emptyImpact();
  }
  function onRemoveOutboundByTag(tag: string) {
    mutate((tt) => applyOutboundDeletion(tt, outboundIndexOf(tt, tag), externalOutbounds));
  }
  const advancedText = useMemo(() => {
    if (advSettings === 'xraySetting') return xraySetting;
    const tpl = templateSettings;
    if (!tpl) return '';
    try {
      switch (advSettings) {
        case 'inboundSettings':
          return JSON.stringify(tpl.inbounds || [], null, 2);
        case 'outboundSettings':
          return JSON.stringify(tpl.outbounds || [], null, 2);
        case 'routingRuleSettings':
          return JSON.stringify(tpl.routing?.rules || [], null, 2);
        default:
          return '';
      }
    } catch {
      return '';
    }
  }, [advSettings, xraySetting, templateSettings]);

  function onAdvancedTextChange(next: string) {
    if (advSettings === 'xraySetting') {
      setXraySetting(next);
      return;
    }
    const parsed = parseJsonArray(next, ADVANCED_JSON);
    setAdvDraft(parsed.ok ? null : { text: next, error: parsed.error, base: templateSettings });
    if (!parsed.ok) return;
    mutate((tt) => {
      switch (advSettings) {
        case 'inboundSettings':
          tt.inbounds = parsed.value as XraySettingsValue['inbounds'];
          break;
        case 'outboundSettings':
          tt.outbounds = parsed.value as XraySettingsValue['outbounds'];
          break;
        case 'routingRuleSettings':
          if (!tt.routing) tt.routing = {};
          tt.routing.rules = parsed.value as NonNullable<XraySettingsValue['routing']>['rules'];
          break;
      }
    });
  }

  function advancedJsonReads(): boolean {
    const parsed = parseTemplateJson(xraySetting, ADVANCED_JSON);
    const error = unreadDraft?.error ?? (parsed.ok ? '' : parsed.error);
    if (error) messageApi.error(error);
    return !error;
  }

  function onSaveAll() {
    if (!advancedJsonReads()) {
      navigate('/xray#advanced');
      return;
    }
    if (templateSettings) {
      const clone = JSON.parse(JSON.stringify(templateSettings));
      ensureMissingBalancerLoopbacks(clone);
      cleanupOrphanedBalancerLoopbacks(clone);
      const cycles = detectBalancerCycles(clone);
      if (cycles.length > 0) {
        const names = cycles.map((c) => c.join(' → ')).join(', ');
        messageApi.error(t('pages.xray.balancer.balancerFallbackCycle') + ' (' + names + ')');
        return;
      }
      const serialized = JSON.stringify(clone, null, 2);
      setXraySetting(serialized);
      setTemplateSettings(clone);
    }
    saveAll();
  }

  const scrollTarget = () => document.getElementById('content-layout') || window;

  const pageClass = `xray-page ${isDark ? 'is-dark' : ''} ${isUltra ? 'is-ultra' : ''}`.trim();

  const sectionBody = (() => {
    switch (activeSection) {
      case 'routing':
        return (
          <RoutingTab
            templateSettings={templateSettings}
            setTemplateSettings={setTemplateSettings}
            inboundTags={inboundTags}
            clientReverseTags={clientReverseTags}
            externalOutbounds={externalOutbounds}
            subscriptionOutboundTags={subscriptionOutboundTags}
            isMobile={isMobile}
          />
        );
      case 'outbound':
        return (
          <OutboundsTab
            templateSettings={templateSettings}
            setTemplateSettings={setTemplateSettings}
            outboundsTraffic={outboundsTraffic}
            outboundTestStates={outboundTestStates}
            testingAll={testingAll}
            inboundTags={inboundTags}
            externalOutbounds={externalOutbounds}
            subscriptionOutbounds={subscriptionOutbounds}
            subscriptionOutboundTags={subscriptionOutboundTags}
            openvpnEnabled={xs.openvpnEnabled}
            openvpnStatuses={xs.openvpnStatuses}
            isMobile={isMobile}
            onResetTraffic={resetOutboundsTraffic}
            onTest={testOutbound}
            onTestAll={testAllOutbounds}
            onShowWarp={() => setWarpOpen(true)}
            onShowNord={() => setNordOpen(true)}
            onShowPia={() => setPiaOpen(true)}
            onRefreshXrayData={fetchAll}
          />
        );
      case 'balancer':
        return (
          <BalancersTab
            templateSettings={templateSettings}
            setTemplateSettings={setTemplateSettings}
            clientReverseTags={clientReverseTags}
            externalOutbounds={externalOutbounds}
            subscriptionOutboundTags={subscriptionOutboundTags}
            isMobile={isMobile}
          />
        );
      case 'dns':
        return (
          <DnsTab templateSettings={templateSettings} setTemplateSettings={setTemplateSettings} />
        );
      case 'advanced':
        return (
          <>
            <div className="advanced-meta">
              <h4>{t('pages.xray.Template')}</h4>
              <p>{t('pages.xray.TemplateDesc')}</p>
            </div>
            <Radio.Group
              value={advSettings}
              buttonStyle="solid"
              size={isMobile ? 'small' : 'middle'}
              style={{ margin: '12px 0' }}
              onChange={(e) => {
                if (advancedJsonReads()) setAdvSettings(e.target.value);
              }}
            >
              <Radio.Button value="xraySetting">{t('pages.xray.completeTemplate')}</Radio.Button>
              <Radio.Button value="inboundSettings">{t('pages.xray.Inbounds')}</Radio.Button>
              <Radio.Button value="outboundSettings">{t('pages.xray.Outbounds')}</Radio.Button>
              <Radio.Button value="routingRuleSettings">{t('pages.xray.Routings')}</Radio.Button>
            </Radio.Group>
            <JsonEditor
              value={unreadDraft?.text ?? advancedText}
              onChange={onAdvancedTextChange}
              minHeight="420px"
              maxHeight="720px"
            />
          </>
        );
      default:
        return (
          <BasicsTab
            templateSettings={templateSettings}
            setTemplateSettings={setTemplateSettings}
            outboundTestUrl={outboundTestUrl}
            onChangeOutboundTestUrl={setOutboundTestUrl}
            onResetDefault={resetToDefault}
          />
        );
    }
  })();

  return (
    <ConfigProvider theme={antdThemeConfig}>
      {messageContextHolder}
      {unsavedModalHolder}
      <Layout className={pageClass}>
        <AppSidebar confirmLeave={confirmLeave} />

        <Layout className="content-shell">
          <Layout.Content id="content-layout" className="content-area">
            <Spin
              aria-live="off"
              spinning={spinning || !fetched}
              delay={200}
              description={t('loading')}
              size="large"
            >
              {!fetched ? (
                <div className="loading-spacer" />
              ) : fetchError ? (
                <Result
                  status="error"
                  title={t('somethingWentWrong')}
                  subTitle={fetchError}
                  extra={
                    <Button type="primary" onClick={fetchAll}>
                      {t('check')}
                    </Button>
                  }
                />
              ) : (
                <Row gutter={[isMobile ? 8 : 16, isMobile ? 8 : 12]}>
                  <Col span={24}>
                    <Card hoverable>
                      <Row className="header-row">
                        <Col xs={24} sm={10} className="header-actions">
                          <Space>
                            <Button type="primary" disabled={!dirty} onClick={onSaveAll}>
                              {t('pages.xray.save')}
                            </Button>
                          </Space>
                        </Col>
                        <Col xs={24} sm={14} className="header-info">
                          <FloatButton.BackTop target={scrollTarget} visibilityHeight={200} />
                          <Alert type="warning" showIcon title={t('pages.settings.infoDesc')} />
                        </Col>
                      </Row>
                    </Card>
                  </Col>

                  <Col span={24}>
                    <Card hoverable>{sectionBody}</Card>
                  </Col>
                </Row>
              )}
            </Spin>
          </Layout.Content>
        </Layout>

        <WarpModal
          open={warpOpen}
          templateSettings={templateSettings}
          onClose={() => setWarpOpen(false)}
          onAddOutbound={onAddOutbound}
          onResetOutbound={onResetOutbound}
          planRemoveOutbound={planRemoveOutboundByTag}
          onRemoveOutbound={onRemoveOutboundByTag}
        />
        <NordModal
          open={nordOpen}
          templateSettings={templateSettings}
          onClose={() => setNordOpen(false)}
          onAddOutbound={onAddOutbound}
          onResetOutbound={onResetOutbound}
        />
        <PiaModal
          open={piaOpen}
          templateSettings={templateSettings}
          onClose={() => setPiaOpen(false)}
          onAddOutbound={onAddOutbound}
          onResetOutbound={onResetOutbound}
        />
      </Layout>
    </ConfigProvider>
  );
}

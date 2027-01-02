import { useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Button,
  Card,
  Col,
  Input,
  Popconfirm,
  Row,
  Select,
  Slider,
  Space,
  Tag,
  Typography,
} from 'antd';
import { DeleteOutlined, PlusOutlined } from '@ant-design/icons';
import type { AllSetting } from '@/models/setting';
import { SettingListItem } from '@/components/ui';
import {
  RIFT_LIMITS,
  isValidHexColor,
  isValidPublicHttpsUrl,
  nextUniqueId,
  parseRiftConfigJson,
  serializeRiftConfig,
  type RiftCustomButton,
  type RiftTheme,
} from './riftTypes';
import {
  RIFT_BUTTON_ICONS,
  RIFT_BUTTON_PLACEMENTS,
  RIFT_BUTTON_STYLES,
  RIFT_THEME_PRESETS,
} from './riftPresets';

interface RiftAppearanceSubTabProps {
  allSetting: AllSetting;
  updateSetting: (patch: Partial<AllSetting>) => void;
}

const COLOR_FIELDS: { key: keyof RiftTheme; labelKey: string; fallback: string }[] = [
  { key: 'accentColor', labelKey: 'pages.settings.subRiftColorAccent', fallback: '#38BDF8' },
  { key: 'borderColor', labelKey: 'pages.settings.subRiftColorBorder', fallback: '#38BDF855' },
  { key: 'titleColor', labelKey: 'pages.settings.subRiftColorText', fallback: '#F8FAFC' },
  { key: 'subtitleColor', labelKey: 'pages.settings.subRiftColorSubtitle', fallback: '#94A3B8' },
  { key: 'cardBgColor', labelKey: 'pages.settings.subRiftColorCardBg', fallback: '#1E293B' },
  {
    key: 'cardBorderColor',
    labelKey: 'pages.settings.subRiftColorCardBorder',
    fallback: '#334155',
  },
  {
    key: 'progressFromColor',
    labelKey: 'pages.settings.subRiftColorProgressFrom',
    fallback: '#38BDF8',
  },
  {
    key: 'progressToColor',
    labelKey: 'pages.settings.subRiftColorProgressTo',
    fallback: '#818CF8',
  },
  { key: 'bannerBgColor', labelKey: 'pages.settings.subRiftColorBannerBg', fallback: '#172554CC' },
  {
    key: 'bannerTextColor',
    labelKey: 'pages.settings.subRiftColorBannerText',
    fallback: '#E0F2FE',
  },
];

function toPickerHex(hex: string, fallback: string): string {
  const s = (hex || fallback).trim();
  if (isValidHexColor(s)) {
    return s.slice(0, 7);
  }
  return fallback.slice(0, 7);
}

interface FastColorFieldProps {
  label: string;
  value: string;
  fallback: string;
  disabled?: boolean;
  onChange: (next: string) => void;
}

function FastColorField({ label, value, fallback, disabled, onChange }: FastColorFieldProps) {
  const [draft, setDraft] = useState<string | null>(null);
  const displayValue = draft !== null ? draft : value;
  const trimmed = displayValue.trim();
  const isInvalid = trimmed !== '' && !isValidHexColor(trimmed);
  const pickerHex = toPickerHex(trimmed || value, fallback);

  return (
    <Space direction="vertical" size={3} style={{ width: '100%' }}>
      <Typography.Text style={{ fontSize: 12 }}>{label}</Typography.Text>
      <div style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
        <input
          type="color"
          aria-label={label}
          disabled={disabled}
          value={pickerHex}
          style={{
            width: 28,
            height: 28,
            padding: 0,
            border: '1px solid rgba(128,128,128,0.35)',
            borderRadius: 6,
            background: 'transparent',
            cursor: disabled ? 'not-allowed' : 'pointer',
            flexShrink: 0,
          }}
          onChange={(e) => {
            const rgb = e.target.value.toUpperCase();
            // Preserve existing alpha suffix if present (#RRGGBBAA).
            const src = trimmed || value || fallback;
            const alpha = src.length === 9 ? src.slice(7, 9).toUpperCase() : '';
            const next = rgb + alpha;
            setDraft(null);
            onChange(next);
          }}
        />
        <Input
          aria-label={`${label} hex`}
          size="small"
          disabled={disabled}
          value={displayValue}
          placeholder={fallback}
          status={isInvalid ? 'error' : undefined}
          maxLength={9}
          style={{ fontFamily: 'monospace', fontSize: 12 }}
          onChange={(e) => {
            const next = e.target.value.toUpperCase();
            setDraft(next);
            const t = next.trim();
            if (t === '' || isValidHexColor(t)) {
              onChange(t);
            }
          }}
          onBlur={() => {
            const t = (draft ?? value).trim();
            if (t === '' || isValidHexColor(t)) {
              setDraft(null);
            }
          }}
        />
      </div>
    </Space>
  );
}

export default function RiftAppearanceSubTab({
  allSetting,
  updateSetting,
}: RiftAppearanceSubTabProps) {
  const { t } = useTranslation();

  const { config, error: parseError } = useMemo(
    () => parseRiftConfigJson(allSetting.subRiftConfigJson),
    [allSetting.subRiftConfigJson],
  );
  const locked = !!parseError;

  const theme: RiftTheme = config.theme ?? {};
  const buttons: RiftCustomButton[] = config.buttons ?? [];
  const storedAngle = theme.bgGradient?.angle ?? 135;
  const [dragAngle, setDragAngle] = useState<number | null>(null);
  const angle = dragAngle ?? storedAngle;

  const hasCustomTheme = Object.keys(theme).length > 0;

  const commit = (nextTheme: RiftTheme, nextButtons: RiftCustomButton[] = buttons) => {
    if (locked) return;
    const cleanedTheme: RiftTheme = {};
    for (const [k, v] of Object.entries(nextTheme)) {
      if (v !== '' && v !== undefined) {
        (cleanedTheme as Record<string, unknown>)[k] = v;
      }
    }
    updateSetting({
      subRiftConfigJson: serializeRiftConfig({
        ...config,
        theme: Object.keys(cleanedTheme).length > 0 ? cleanedTheme : undefined,
        buttons: nextButtons.length > 0 ? nextButtons : undefined,
      }),
    });
  };

  const updateTheme = (patch: Partial<RiftTheme>) => {
    commit({ ...theme, ...patch });
  };

  const updateGradient = (patch: Partial<{ from: string; to: string; angle: number }>) => {
    const prev = theme.bgGradient ?? { from: '#0F172A', to: '#1E1B4B', angle: 135 };
    commit({
      ...theme,
      bgGradient: { ...prev, ...patch },
    });
  };

  const applyPreset = (presetId: string) => {
    const preset = RIFT_THEME_PRESETS.find((p) => p.id === presetId);
    if (!preset) return;
    setDragAngle(null);
    commit(structuredClone(preset.theme));
  };

  const addButton = () => {
    if (locked || buttons.length >= RIFT_LIMITS.maxButtons) return;
    const id = nextUniqueId(
      'btn_',
      buttons.map((b) => b.id),
      buttons.length + 1,
    );
    const isFirst = buttons.length === 0;
    const next: RiftCustomButton = {
      id,
      label: isFirst
        ? t('pages.settings.subRiftButtonDefaultRenew')
        : `${t('pages.settings.subRiftButtonDefaultLabel')} ${buttons.length + 1}`,
      url: '',
      icon: isFirst ? 'credit-card' : 'globe',
      style: isFirst ? 'accent' : 'glass',
      placement: 'header',
    };
    commit(theme, [...buttons, next]);
  };

  const updateButton = (index: number, patch: Partial<RiftCustomButton>) => {
    commit(
      theme,
      buttons.map((b, i) => (i === index ? { ...b, ...patch } : b)),
    );
  };

  const removeButton = (index: number) => {
    commit(
      theme,
      buttons.filter((_, i) => i !== index),
    );
  };

  const gradFrom = theme.bgGradient?.from || '#0F172A';
  const gradTo = theme.bgGradient?.to || '#1E1B4B';
  const borderColor = theme.borderColor || '#38BDF855';
  const titleColor = theme.titleColor || '#F8FAFC';
  const subtitleColor = theme.subtitleColor || '#94A3B8';
  const accentColor = theme.accentColor || '#38BDF8';
  const cardBgColor = theme.cardBgColor || '#1E293B';
  const cardActiveBorder = theme.cardActiveBorderColor || accentColor;
  const cardTitleColor = theme.cardTitleColor || titleColor;
  const progressFrom = theme.progressFromColor || accentColor;
  const progressTo = theme.progressToColor || '#818CF8';
  const bannerBg = theme.bannerBgColor || '#172554CC';
  const bannerText = theme.bannerTextColor || '#E0F2FE';
  const badgeRadiusPx = theme.badgeRadius === 'sharp' ? 4 : theme.badgeRadius === 'soft' ? 8 : 999;

  return (
    <Row gutter={[16, 16]}>
      <Col xs={24} lg={14}>
        <SettingListItem
          paddings="small"
          title={t('pages.settings.subRiftThemePresets')}
          description={t('pages.settings.subRiftThemePresetsDesc')}
        >
          <Space wrap>
            {RIFT_THEME_PRESETS.map((p) => {
              const btn = (
                <Button
                  key={p.id}
                  size="small"
                  disabled={locked}
                  onClick={hasCustomTheme ? undefined : () => applyPreset(p.id)}
                >
                  <span
                    style={{
                      display: 'inline-block',
                      width: 10,
                      height: 10,
                      borderRadius: 99,
                      background: p.dotColor,
                      marginRight: 6,
                    }}
                  />
                  {t(p.nameKey)}
                </Button>
              );
              return hasCustomTheme && !locked ? (
                <Popconfirm
                  key={p.id}
                  title={t(p.nameKey)}
                  description={t('pages.settings.subRiftApplyThemePresetConfirm')}
                  onConfirm={() => applyPreset(p.id)}
                >
                  {btn}
                </Popconfirm>
              ) : (
                btn
              );
            })}
          </Space>
        </SettingListItem>

        <Card size="small" style={{ marginTop: 12 }} title={t('pages.settings.subRiftColorsTitle')}>
          <Row gutter={[12, 10]}>
            <Col xs={12} sm={8}>
              <FastColorField
                label={t('pages.settings.subRiftColorBgStart')}
                value={theme.bgGradient?.from || ''}
                fallback="#0F172A"
                disabled={locked}
                onChange={(v) => updateGradient({ from: v || '#0F172A' })}
              />
            </Col>
            <Col xs={12} sm={8}>
              <FastColorField
                label={t('pages.settings.subRiftColorBgEnd')}
                value={theme.bgGradient?.to || ''}
                fallback="#1E1B4B"
                disabled={locked}
                onChange={(v) => updateGradient({ to: v || '#1E1B4B' })}
              />
            </Col>
            {COLOR_FIELDS.map(({ key, labelKey, fallback }) => (
              <Col xs={12} sm={8} key={key}>
                <FastColorField
                  label={t(labelKey)}
                  value={(theme[key] as string | undefined) || ''}
                  fallback={fallback}
                  disabled={locked}
                  onChange={(v) => updateTheme({ [key]: v || undefined })}
                />
              </Col>
            ))}
          </Row>

          <Row gutter={[12, 10]} style={{ marginTop: 14 }}>
            <Col xs={24} sm={14}>
              <Typography.Text style={{ fontSize: 12 }}>
                {t('pages.settings.subRiftGradientAngle')}: {angle}°
              </Typography.Text>
              <Slider
                disabled={locked}
                min={0}
                max={360}
                value={angle}
                ariaLabelForHandle={t('pages.settings.subRiftGradientAngle')}
                onChange={(v) => setDragAngle(v)}
                onChangeComplete={(v) => {
                  setDragAngle(null);
                  updateGradient({ angle: v });
                }}
              />
            </Col>
            <Col xs={24} sm={10}>
              <Typography.Text style={{ fontSize: 12, display: 'block', marginBottom: 4 }}>
                {t('pages.settings.subRiftBadgeRadius')}
              </Typography.Text>
              <Select
                aria-label={t('pages.settings.subRiftBadgeRadius')}
                disabled={locked}
                value={theme.badgeRadius || 'pill'}
                style={{ width: '100%' }}
                popupMatchSelectWidth={false}
                onChange={(v) => updateTheme({ badgeRadius: v })}
                options={[
                  { value: 'pill', label: t('pages.settings.subRiftBadgePill') },
                  { value: 'soft', label: t('pages.settings.subRiftBadgeSoft') },
                  { value: 'sharp', label: t('pages.settings.subRiftBadgeSharp') },
                ]}
              />
            </Col>
          </Row>
        </Card>

        <Card
          size="small"
          style={{ marginTop: 12 }}
          title={
            <Space>
              <span>{t('pages.settings.subRiftButtonsTitle')}</span>
              <Tag color={buttons.length >= RIFT_LIMITS.maxButtons ? 'orange' : 'blue'}>
                {buttons.length} / {RIFT_LIMITS.maxButtons}
              </Tag>
            </Space>
          }
          extra={
            <Button
              size="small"
              icon={<PlusOutlined aria-hidden />}
              disabled={locked || buttons.length >= RIFT_LIMITS.maxButtons}
              onClick={addButton}
            >
              {t('pages.settings.subRiftAddButton')}
            </Button>
          }
        >
          {buttons.length === 0 ? (
            <Typography.Text type="secondary">
              {t('pages.settings.subRiftNoButtons')}
            </Typography.Text>
          ) : (
            <Space direction="vertical" style={{ width: '100%' }} size="small">
              {buttons.map((b, idx) => (
                <Card key={b.id || idx} size="small" type="inner">
                  <Space wrap style={{ width: '100%' }}>
                    <Input
                      aria-label={t('pages.settings.subRiftButtonLabelField')}
                      disabled={locked}
                      value={b.label}
                      maxLength={24}
                      status={!b.label.trim() ? 'error' : undefined}
                      placeholder={t('pages.settings.subRiftButtonLabelField')}
                      style={{ width: 135 }}
                      onChange={(e) => updateButton(idx, { label: e.target.value })}
                    />
                    <Input
                      aria-label={t('pages.settings.subRiftButtonUrlField')}
                      disabled={locked}
                      value={b.url}
                      maxLength={512}
                      status={!isValidPublicHttpsUrl(b.url) ? 'error' : undefined}
                      placeholder="https://..."
                      style={{ width: 200 }}
                      onChange={(e) => updateButton(idx, { url: e.target.value })}
                    />
                    <Select
                      aria-label={t('pages.settings.subRiftButtonIconField')}
                      disabled={locked}
                      value={b.icon || 'globe'}
                      style={{ width: 135 }}
                      popupMatchSelectWidth={false}
                      onChange={(v) => updateButton(idx, { icon: v })}
                      options={RIFT_BUTTON_ICONS.map((ic) => ({ value: ic, label: ic }))}
                    />
                    <Select
                      aria-label={t('pages.settings.subRiftButtonStyleField')}
                      disabled={locked}
                      value={b.style || 'glass'}
                      style={{ width: 120 }}
                      popupMatchSelectWidth={false}
                      onChange={(v) => updateButton(idx, { style: v })}
                      options={RIFT_BUTTON_STYLES.map((st) => ({
                        value: st,
                        label:
                          st === 'accent'
                            ? t('pages.settings.subRiftButtonStyleAccent')
                            : st === 'success'
                              ? t('pages.settings.subRiftButtonStyleSuccess')
                              : st === 'warning'
                                ? t('pages.settings.subRiftButtonStyleWarning')
                                : st === 'danger'
                                  ? t('pages.settings.subRiftButtonStyleDanger')
                                  : t('pages.settings.subRiftButtonStyleGlass'),
                      }))}
                    />
                    <Select
                      aria-label={t('pages.settings.subRiftButtonPlacementField')}
                      disabled={locked}
                      value={b.placement || 'header'}
                      style={{ width: 115 }}
                      popupMatchSelectWidth={false}
                      onChange={(v) => updateButton(idx, { placement: v })}
                      options={RIFT_BUTTON_PLACEMENTS.map((pl) => ({
                        value: pl,
                        label:
                          pl === 'banner'
                            ? t('pages.settings.subRiftButtonPlacementBanner')
                            : pl === 'both'
                              ? t('pages.settings.subRiftButtonPlacementBoth')
                              : t('pages.settings.subRiftButtonPlacementHeader'),
                      }))}
                    />
                    <Button
                      danger
                      size="small"
                      disabled={locked}
                      aria-label={t('delete')}
                      icon={<DeleteOutlined aria-hidden />}
                      onClick={() => removeButton(idx)}
                    />
                  </Space>
                </Card>
              ))}
            </Space>
          )}
        </Card>
      </Col>

      <Col xs={24} lg={10}>
        <Card size="small" title={t('pages.settings.subRiftLivePreview')}>
          <div
            aria-hidden="true"
            style={{
              background: `linear-gradient(${angle}deg, ${gradFrom}, ${gradTo})`,
              color: titleColor,
              border: `1px solid ${borderColor}`,
              borderRadius: 16,
              padding: 18,
            }}
          >
            <div
              style={{
                display: 'flex',
                alignItems: 'flex-start',
                justifyContent: 'space-between',
                gap: 10,
                marginBottom: 12,
              }}
            >
              <div>
                <div style={{ fontWeight: 700, fontSize: 16, color: titleColor }}>
                  {allSetting.subTitle || t('pages.settings.subRiftPreviewProviderName')}
                </div>
                <div style={{ fontSize: 12, color: subtitleColor, marginTop: 2 }}>
                  {t('pages.settings.subRiftPreviewSubMeta')}
                </div>
              </div>
              <div
                style={{ display: 'flex', flexWrap: 'wrap', gap: 6, justifyContent: 'flex-end' }}
              >
                {(buttons.length > 0
                  ? buttons
                  : [
                      {
                        id: 'demo1',
                        label: t('pages.settings.subRiftButtonDefaultRenew'),
                        style: 'accent' as const,
                        url: '',
                      },
                      {
                        id: 'demo2',
                        label: t('pages.settings.subRiftPreviewChannelBtn'),
                        style: 'glass' as const,
                        url: '',
                      },
                    ]
                ).map((b, i) => {
                  const isAccent = b.style === 'accent';
                  return (
                    <span
                      key={i}
                      style={{
                        padding: '4px 12px',
                        borderRadius: badgeRadiusPx,
                        fontSize: 11,
                        fontWeight: 600,
                        background: isAccent ? accentColor : 'rgba(255,255,255,0.1)',
                        color: isAccent ? '#fff' : titleColor,
                        border: `1px solid ${borderColor}`,
                      }}
                    >
                      {b.label || t('pages.settings.subRiftPreviewActionFallback')}
                    </span>
                  );
                })}
              </div>
            </div>

            <div
              style={{
                height: 6,
                borderRadius: 99,
                background: 'rgba(255,255,255,0.12)',
                overflow: 'hidden',
                marginBottom: 14,
              }}
            >
              <div
                style={{
                  width: '62%',
                  height: '100%',
                  background: `linear-gradient(90deg, ${progressFrom}, ${progressTo})`,
                }}
              />
            </div>

            <div
              style={{
                background: cardBgColor,
                border: `1px solid ${cardActiveBorder}`,
                borderRadius: 12,
                padding: '10px 14px',
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                marginBottom: 10,
              }}
            >
              <div>
                <div style={{ fontWeight: 600, fontSize: 13, color: cardTitleColor }}>
                  {t('pages.settings.subRiftPreviewPrimaryNode')}
                </div>
                <div style={{ display: 'flex', gap: 6, marginTop: 4 }}>
                  <span
                    style={{
                      fontSize: 10,
                      padding: '1px 7px',
                      borderRadius: badgeRadiusPx,
                      background: 'rgba(255,255,255,0.1)',
                      color: subtitleColor,
                    }}
                  >
                    VLESS
                  </span>
                  <span
                    style={{
                      fontSize: 10,
                      padding: '1px 7px',
                      borderRadius: badgeRadiusPx,
                      background: 'rgba(255,255,255,0.1)',
                      color: subtitleColor,
                    }}
                  >
                    REALITY
                  </span>
                </div>
              </div>
              <span style={{ fontWeight: 600, fontSize: 12, color: accentColor }}>42 ms</span>
            </div>

            <div
              style={{
                background: bannerBg,
                color: bannerText,
                borderRadius: 10,
                padding: '8px 12px',
                fontSize: 12,
                border: `1px solid ${borderColor}`,
              }}
            >
              {allSetting.subRiftAnnounce || t('pages.settings.subRiftPreviewAnnounceFallback')}
            </div>
          </div>
        </Card>
      </Col>
    </Row>
  );
}

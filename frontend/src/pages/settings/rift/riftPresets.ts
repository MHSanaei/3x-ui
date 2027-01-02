import type { RiftDNSConfig, RiftRoutingConfig, RiftTheme } from './riftTypes';

export const RIFT_EMOJI_TRIGGERS = [
  { emoji: '🖥', labelKey: 'pages.settings.subRiftTriggerDesktop' },
  { emoji: '📱', labelKey: 'pages.settings.subRiftTriggerMobile' },
  { emoji: '🛜', labelKey: 'pages.settings.subRiftTriggerWifi' },
  { emoji: '📶', labelKey: 'pages.settings.subRiftTriggerCellular' },
  { emoji: '🔔', labelKey: 'pages.settings.subRiftTriggerAlert' },
  { emoji: '⚠', labelKey: 'pages.settings.subRiftTriggerWarning' },
  { emoji: '❓', labelKey: 'pages.settings.subRiftTriggerHelp' },
] as const;

export const RIFT_BUTTON_ICONS = [
  'globe',
  'send',
  'message-circle',
  'shield',
  'credit-card',
  'life-buoy',
  'zap',
  'star',
  'bell',
  'external-link',
  'sparkles',
  'book-open',
] as const;

export const RIFT_BUTTON_STYLES = ['glass', 'accent', 'success', 'warning', 'danger'] as const;
export const RIFT_BUTTON_PLACEMENTS = ['header', 'banner', 'both'] as const;

export const RIFT_ROUTING_PRESETS: Record<
  string,
  {
    labelKey: string;
    groupNameKeys?: Record<string, string>;
    routing: RiftRoutingConfig;
    dns?: RiftDNSConfig;
  }
> = {
  'ru-hybrid': {
    labelKey: 'pages.settings.subRiftPresetRuBypass',
    groupNameKeys: {
      main: 'pages.settings.subRiftPresetGroupMain',
      ai: 'pages.settings.subRiftPresetGroupAi',
    },
    routing: {
      preferred_mode: 'grouped',
      standard: {
        route_order: 'block-proxy-direct',
        direct: ['geosite:private', 'geosite:ru'],
        proxy: ['geosite:openai', 'geosite:youtube'],
        block: ['geosite:category-ads-all'],
        direct_ips: ['geoip:private', 'geoip:ru'],
      },
      grouped: {
        groups: [
          { id: 'main', name: '⚡ Main', type: 'select', filter: '.*', default: 'auto' },
          {
            id: 'ai',
            name: '🤖 AI',
            type: 'url-test',
            filter: 'US|NL|DE|SE|FI',
            interval_sec: 300,
          },
        ],
        rules: [
          { match: 'geosite:category-ads-all', target: 'BLOCK' },
          { match: 'geosite:openai', target: 'ai' },
          { match: 'domain:claude.ai', target: 'ai' },
          { match: 'geosite:ru', target: 'DIRECT' },
          { match: 'geoip:private', target: 'DIRECT' },
        ],
      },
    },
    dns: {
      remote: 'https://1.1.1.1/dns-query',
      direct: '77.88.8.8',
      fake_dns: true,
    },
  },
  'ir-bypass': {
    labelKey: 'pages.settings.subRiftPresetIrBypass',
    routing: {
      preferred_mode: 'standard',
      standard: {
        route_order: 'block-proxy-direct',
        direct: ['geosite:private', 'geosite:ir'],
        block: ['geosite:category-ads-all'],
        direct_ips: ['geoip:private', 'geoip:ir'],
      },
    },
  },
  'cn-direct': {
    labelKey: 'pages.settings.subRiftPresetCnDirect',
    routing: {
      preferred_mode: 'standard',
      standard: {
        route_order: 'block-proxy-direct',
        direct: ['geosite:private', 'geosite:cn'],
        block: ['geosite:category-ads-all'],
        direct_ips: ['geoip:private', 'geoip:cn'],
      },
    },
  },
  'global-clean': {
    labelKey: 'pages.settings.subRiftPresetGlobal',
    routing: {
      preferred_mode: 'standard',
      standard: {
        route_order: 'block-proxy-direct',
        direct: ['geosite:private'],
        block: ['geosite:category-ads-all'],
        direct_ips: ['geoip:private'],
      },
    },
  },
};

export interface RiftThemePreset {
  id: string;
  nameKey: string;
  dotColor: string;
  theme: RiftTheme;
}

/** 5 presets from Rift Provider Guide v1 + Minimal Light. */
export const RIFT_THEME_PRESETS: RiftThemePreset[] = [
  {
    id: 'cyber-ice',
    nameKey: 'pages.settings.subRiftThemePresetCyberIce',
    dotColor: '#38BDF8',
    theme: {
      bgGradient: { from: '#0F172A', to: '#1E1B4B', angle: 135 },
      borderColor: '#38BDF855',
      titleColor: '#F8FAFC',
      subtitleColor: '#94A3B8',
      accentColor: '#38BDF8',
      cardBgColor: '#1E293B',
      cardBorderColor: '#334155',
      cardActiveBorderColor: '#38BDF8',
      cardTitleColor: '#F8FAFC',
      badgeRadius: 'pill',
      progressFromColor: '#38BDF8',
      progressToColor: '#818CF8',
      bannerBgColor: '#172554CC',
      bannerTextColor: '#E0F2FE',
    },
  },
  {
    id: 'crimson-glass',
    nameKey: 'pages.settings.subRiftThemePresetCrimsonGlass',
    dotColor: '#F43F5E',
    theme: {
      bgGradient: { from: '#1A0B12', to: '#2B111C', angle: 135 },
      borderColor: '#F43F5E55',
      titleColor: '#FFF1F2',
      subtitleColor: '#FDA4AF',
      accentColor: '#F43F5E',
      cardBgColor: '#27121B',
      cardBorderColor: '#4C1D2D',
      cardActiveBorderColor: '#F43F5E',
      cardTitleColor: '#FFF1F2',
      badgeRadius: 'soft',
      progressFromColor: '#F43F5E',
      progressToColor: '#FB7185',
      bannerBgColor: '#4C0519CC',
      bannerTextColor: '#FFE4E6',
    },
  },
  {
    id: 'emerald-forest',
    nameKey: 'pages.settings.subRiftThemePresetEmeraldForest',
    dotColor: '#10B981',
    theme: {
      bgGradient: { from: '#071B17', to: '#0E2E26', angle: 145 },
      borderColor: '#10B98155',
      titleColor: '#ECFDF5',
      subtitleColor: '#6EE7B7',
      accentColor: '#10B981',
      cardBgColor: '#0C2620',
      cardBorderColor: '#154337',
      cardActiveBorderColor: '#10B981',
      cardTitleColor: '#ECFDF5',
      badgeRadius: 'pill',
      progressFromColor: '#10B981',
      progressToColor: '#34D399',
      bannerBgColor: '#064E3BCC',
      bannerTextColor: '#D1FAE5',
    },
  },
  {
    id: 'midnight-gold',
    nameKey: 'pages.settings.subRiftThemePresetMidnightGold',
    dotColor: '#F59E0B',
    theme: {
      bgGradient: { from: '#13111C', to: '#231C10', angle: 135 },
      borderColor: '#F59E0B55',
      titleColor: '#FEFCE8',
      subtitleColor: '#FCD34D',
      accentColor: '#F59E0B',
      cardBgColor: '#1E1A16',
      cardBorderColor: '#3D311E',
      cardActiveBorderColor: '#F59E0B',
      cardTitleColor: '#FEFCE8',
      badgeRadius: 'soft',
      progressFromColor: '#F59E0B',
      progressToColor: '#FBBF24',
      bannerBgColor: '#451A03CC',
      bannerTextColor: '#FEF3C7',
    },
  },
  {
    id: 'minimal-light',
    nameKey: 'pages.settings.subRiftThemePresetMinimalLight',
    dotColor: '#4F46E5',
    theme: {
      bgGradient: { from: '#FFFFFF', to: '#F1F5F9', angle: 135 },
      borderColor: '#CBD5E1CC',
      titleColor: '#0F172A',
      subtitleColor: '#475569',
      accentColor: '#4F46E5',
      cardBgColor: '#FFFFFF',
      cardBorderColor: '#E2E8F0',
      cardActiveBorderColor: '#4F46E5',
      cardTitleColor: '#0F172A',
      badgeRadius: 'pill',
      progressFromColor: '#4F46E5',
      progressToColor: '#0EA5E9',
      bannerBgColor: '#EEF2FFCC',
      bannerTextColor: '#312E81',
    },
  },
];

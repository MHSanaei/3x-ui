import { lazy } from 'react';
import type { ComponentType } from 'react';
import {
  ApiOutlined,
  ClusterOutlined,
  CrownOutlined,
  DashboardOutlined,
  DeploymentUnitOutlined,
  ExportOutlined,
  GlobalOutlined,
  ImportOutlined,
  SafetyCertificateOutlined,
  SettingOutlined,
  SwapOutlined,
  TagsOutlined,
  TeamOutlined,
  ToolOutlined,
} from '@ant-design/icons';

const IndexPage = lazy(() => import('@/pages/index/IndexPage'));
const InboundsPage = lazy(() => import('@/pages/inbounds/InboundsPage'));
const ClientsPage = lazy(() => import('@/pages/clients/ClientsPage'));
const GroupsPage = lazy(() => import('@/pages/groups/GroupsPage'));
const NodesPage = lazy(() => import('@/pages/nodes/NodesPage'));
const HostsPage = lazy(() => import('@/pages/hosts/HostsPage'));
const SettingsPage = lazy(() => import('@/pages/settings/SettingsPage'));
const XrayPage = lazy(() => import('@/pages/xray/XrayPage'));
const ApiDocsPage = lazy(() => import('@/pages/api-docs/ApiDocsPage'));
const SponsorsPage = lazy(() => import('@/pages/sponsors/SponsorsPage'));
const AdminsPage = lazy(() => import('@/pages/admins/AdminsPage'));
const TunnelsPage = lazy(() => import('@/pages/tunnels/TunnelsPage'));

export interface PanelRoute {
  path: string;
  titleKey: string;
  icon: ComponentType;
  component: ComponentType;
  /** Capability required to see the entry; admins bypass it. */
  permission?: string;
}

// The router, the sidebar, the page titles and the command palette all read this list, so a
// page cannot go missing from one of them.
export const PANEL_ROUTES: PanelRoute[] = [
  {
    path: '/',
    titleKey: 'menu.dashboard',
    icon: DashboardOutlined,
    component: IndexPage,
    permission: 'dashboard.view',
  },
  {
    path: '/inbounds',
    titleKey: 'menu.inbounds',
    icon: ImportOutlined,
    component: InboundsPage,
    permission: 'inbounds.view',
  },
  {
    path: '/clients',
    titleKey: 'menu.clients',
    icon: TeamOutlined,
    component: ClientsPage,
    permission: 'clients.view',
  },
  {
    path: '/groups',
    titleKey: 'menu.groups',
    icon: TagsOutlined,
    component: GroupsPage,
    permission: 'clients.view',
  },
  {
    path: '/nodes',
    titleKey: 'menu.nodes',
    icon: ClusterOutlined,
    component: NodesPage,
    permission: 'nodes.view',
  },
  {
    path: '/hosts',
    titleKey: 'menu.hosts',
    icon: GlobalOutlined,
    component: HostsPage,
    permission: 'hosts.view',
  },
  {
    path: '/tunnels',
    titleKey: 'menu.tunnels',
    icon: DeploymentUnitOutlined,
    component: TunnelsPage,
    permission: 'virtual_tunnels.view',
  },
  {
    path: '/outbound',
    titleKey: 'menu.outbounds',
    icon: ExportOutlined,
    component: XrayPage,
    permission: 'xray.view',
  },
  {
    path: '/routing',
    titleKey: 'menu.routing',
    icon: SwapOutlined,
    component: XrayPage,
    permission: 'xray.view',
  },
  {
    path: '/settings',
    titleKey: 'menu.settings',
    icon: SettingOutlined,
    component: SettingsPage,
    permission: 'settings.view',
  },
  {
    path: '/xray',
    titleKey: 'menu.xray',
    icon: ToolOutlined,
    component: XrayPage,
    permission: 'xray.view',
  },
  {
    path: '/admins',
    titleKey: 'menu.admins',
    icon: SafetyCertificateOutlined,
    component: AdminsPage,
    permission: 'admins.view',
  },
  {
    path: '/api-docs',
    titleKey: 'menu.apiDocs',
    icon: ApiOutlined,
    component: ApiDocsPage,
    permission: 'api_docs.view',
  },
  {
    path: '/sponsors',
    titleKey: 'menu.sponsors',
    icon: CrownOutlined,
    component: SponsorsPage,
    permission: 'dashboard.view',
  },
];

export const PANEL_ROUTE_PATHS = PANEL_ROUTES.map((route) => route.path);

export const XRAY_ROUTE_PATHS = new Set(
  PANEL_ROUTES.filter((route) => route.component === XrayPage).map((route) => route.path),
);

export const PANEL_TITLE_KEYS: Record<string, string> = Object.fromEntries(
  PANEL_ROUTES.map((route) => [route.path, route.titleKey]),
);

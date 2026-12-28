import { ConfigProvider, Layout, Result, Button, Spin } from 'antd';
import { useTranslation } from 'react-i18next';
import { useMeshAdmission } from '@/api/queries/useMeshAdmission';
import { useTheme } from '@/hooks/useTheme';
import AppSidebar from '@/layouts/AppSidebar';
import TsubasaMeshPreview from './TsubasaMeshPreview';

export default function TsubasaMeshPage() {
  const { t } = useTranslation();
  const { admitted, loading, failed, refresh } = useMeshAdmission();
  const { isDark, isUltra, antdThemeConfig } = useTheme();
  const className = ['mesh-page', isDark && 'is-dark', isUltra && 'is-ultra']
    .filter(Boolean)
    .join(' ');
  return (
    <ConfigProvider theme={antdThemeConfig}>
      <Layout className={className}>
        <AppSidebar />
        <Layout className="content-shell">
          <Layout.Content id="content-layout" className="content-area">
            {loading ? (
              <Spin />
            ) : admitted ? (
              <TsubasaMeshPreview admitted />
            ) : (
              <Result
                status={failed ? 'error' : 'warning'}
                title={t('pages.mesh.unavailable')}
                extra={<Button onClick={() => void refresh()}>{t('refresh')}</Button>}
              />
            )}
          </Layout.Content>
        </Layout>
      </Layout>
    </ConfigProvider>
  );
}

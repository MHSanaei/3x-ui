import { message } from 'antd';
import { createRoot } from 'react-dom/client';
import { MemoryRouter, Route, Routes } from 'react-router';
import 'antd/dist/reset.css';
import '@/styles/utils.css';
import '@/styles/page-shell.css';
import '@/styles/page-cards.css';

import { setupHttp } from '@/api/http-init';
import { QueryProvider } from '@/api/QueryProvider';
import { ThemeProvider } from '@/hooks/useTheme';
import { AntdRootConfig } from '@/i18n/AntdRootConfig';
import { readyI18n } from '@/i18n/react';
import PanelLayout from '@/layouts/PanelLayout';
import InboundsPage from '@/pages/inbounds/InboundsPage';

const summaryMode = new URLSearchParams(window.location.search).get('mode') === 'summary';
window.X_UI_BASE_PATH = '/';
setupHttp();
message.config({ getContainer: () => document.getElementById('message')! });
await readyI18n();
createRoot(document.getElementById('app')!).render(
  <AntdRootConfig>
    <ThemeProvider>
      <QueryProvider>
        <MemoryRouter initialEntries={['/panel/inbounds']}>
          <Routes>
            <Route element={<PanelLayout />}>
              <Route path="/panel/inbounds" element={<InboundsPage summaryMode={summaryMode} />} />
            </Route>
          </Routes>
        </MemoryRouter>
      </QueryProvider>
    </ThemeProvider>
  </AntdRootConfig>,
);
